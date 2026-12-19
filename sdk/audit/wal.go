package audit

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Append-only segmented WAL for the async audit batcher.
//
// Each frame is:
//
//	[4-byte big-endian payload length][4-byte big-endian IEEE CRC32][JSON(Record)]
//
// Frames are written in a single O_APPEND write(2) syscall into the OS page
// cache so AppendAsync survives process crashes (SIGKILL / panic / OOM) with
// microsecond latency. Once the background writer commits a segment's records
// into the hash-chained audit_log table, the segment file is unlinked.
//
// Segment files are named "<dbPath>.awal.<20-digit-seq>". Because they do not
// end in ".db", trail.chains() never mistakes a WAL segment for a chain file,
// and they never collide with SQLite's own "-wal" / "-shm" files.
const (
	walExt           = ".awal."
	walHeaderBytes   = 8
	maxWALFrameBytes = 16 << 20 // 16 MiB sanity cap per frame on recovery
)

type walSegment struct {
	id   uint64
	path string
	file *os.File
	buf  []byte
}

func openWALSegment(prefix string, id uint64) (*walSegment, error) {
	path := fmt.Sprintf("%s%s%020d", prefix, walExt, id)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("audit: open wal segment: %w", err)
	}
	return &walSegment{
		id:   id,
		path: path,
		file: f,
		buf:  make([]byte, 0, 1024),
	}, nil
}

// appendFrame writes one CRC32-framed JSON record payload in a single write syscall.
func (s *walSegment) appendFrame(payload []byte) error {
	if len(payload) == 0 || len(payload) > maxWALFrameBytes {
		return fmt.Errorf("audit: wal frame size out of range: %d", len(payload))
	}
	need := walHeaderBytes + len(payload)
	if cap(s.buf) < need {
		s.buf = make([]byte, need)
	} else {
		s.buf = s.buf[:need]
	}
	binary.BigEndian.PutUint32(s.buf[0:4], uint32(len(payload)))
	binary.BigEndian.PutUint32(s.buf[4:8], crc32.ChecksumIEEE(payload))
	copy(s.buf[8:], payload)

	n, err := s.file.Write(s.buf)
	if err != nil {
		return fmt.Errorf("audit: write wal: %w", err)
	}
	if n != len(s.buf) {
		return fmt.Errorf("audit: short wal write: %d/%d", n, len(s.buf))
	}
	return nil
}

func (s *walSegment) close() error {
	if s == nil || s.file == nil {
		return nil
	}
	err := s.file.Close()
	s.file = nil
	return err
}

type walSegInfo struct {
	id   uint64
	path string
}

// listWALSegments returns all WAL segments for prefix sorted by ascending id.
func listWALSegments(prefix string) ([]walSegInfo, error) {
	if prefix == "" {
		return nil, nil
	}
	dir := filepath.Dir(prefix)
	base := filepath.Base(prefix) + walExt
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("audit: list wal dir: %w", err)
	}
	var segs []walSegInfo
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasPrefix(name, base) {
			continue
		}
		rawID := strings.TrimPrefix(name, base)
		id, err := strconv.ParseUint(rawID, 10, 64)
		if err != nil {
			continue
		}
		segs = append(segs, walSegInfo{
			id:   id,
			path: filepath.Join(dir, name),
		})
	}
	sort.Slice(segs, func(i, j int) bool { return segs[i].id < segs[j].id })
	return segs, nil
}

// readWALSegment decodes all complete, CRC32-valid records from a WAL segment.
// A truncated or checksum-mismatched tail frame (caused by a crash mid-write)
// terminates reading cleanly while preserving every earlier valid record.
func readWALSegment(path string) ([]Record, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("audit: open wal for recovery: %w", err)
	}
	defer func() { _ = f.Close() }()

	var (
		recs []Record
		hdr  [walHeaderBytes]byte
	)
	for {
		_, err := io.ReadFull(f, hdr[:])
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("audit: read wal header: %w", err)
		}
		n := binary.BigEndian.Uint32(hdr[0:4])
		wantCRC := binary.BigEndian.Uint32(hdr[4:8])
		if n == 0 || n > maxWALFrameBytes {
			// Torn/corrupted tail header; stop cleanly.
			break
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(f, payload); err != nil {
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				break
			}
			return nil, fmt.Errorf("audit: read wal payload: %w", err)
		}
		if crc32.ChecksumIEEE(payload) != wantCRC {
			// Torn/corrupted tail frame; stop cleanly.
			break
		}
		var rec Record
		if err := json.Unmarshal(payload, &rec); err != nil {
			break
		}
		rec.Seq = 0
		rec.PrevHash = ""
		rec.Hash = ""
		recs = append(recs, rec)
	}
	return recs, nil
}

// canonicalContentEqual compares two records ignoring chain-assigned fields
// (Seq, PrevHash, Hash) and normalizing Time to UTC RFC3339Nano. Used during
// WAL crash recovery to deduplicate a segment that committed right before a
// crash prior to segment unlink.
func canonicalContentEqual(a, b Record) bool {
	a.Seq, a.PrevHash, a.Hash = 0, "", ""
	b.Seq, b.PrevHash, b.Hash = 0, "", ""
	a.Time = a.Time.UTC()
	b.Time = b.Time.UTC()
	ba, errA := json.Marshal(a)
	bb, errB := json.Marshal(b)
	if errA != nil || errB != nil {
		return false
	}
	return string(ba) == string(bb)
}
