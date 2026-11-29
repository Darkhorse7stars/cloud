package main

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
)

// The OCI image spec's media types, and the layout's two fixed files.
const (
	mediaIndex    = "application/vnd.oci.image.index.v1+json"
	mediaManifest = "application/vnd.oci.image.manifest.v1+json"
	mediaConfig   = "application/vnd.oci.image.config.v1+json"
	mediaLayer    = "application/vnd.oci.image.layer.v1.tar+zstd"

	layoutFile = "oci-layout"
	indexFile  = "index.json"
	// cacheFile remembers which layer a set of files made, so an unchanged app is
	// not compressed again. It is beside the spec's files, not one of them.
	cacheFile = ".pack.json"
)

type platform struct {
	Architecture string `json:"architecture"`
	OS           string `json:"os"`
	Variant      string `json:"variant,omitempty"`
}

type descriptor struct {
	MediaType   string            `json:"mediaType"`
	Digest      string            `json:"digest"`
	Size        int64             `json:"size"`
	Annotations map[string]string `json:"annotations,omitempty"`
	Platform    *platform         `json:"platform,omitempty"`
}

type index struct {
	SchemaVersion int          `json:"schemaVersion"`
	MediaType     string       `json:"mediaType"`
	Manifests     []descriptor `json:"manifests"`
}

type manifest struct {
	SchemaVersion int          `json:"schemaVersion"`
	MediaType     string       `json:"mediaType"`
	Config        descriptor   `json:"config"`
	Layers        []descriptor `json:"layers"`
}

// config is the part of an image's configuration this writes and reads. A field the
// runtime image states and this does not name is not carried over, on purpose: the
// image runs what is declared here.
type config struct {
	Architecture string `json:"architecture"`
	OS           string `json:"os"`
	Variant      string `json:"variant,omitempty"`
	Config       struct {
		User         string              `json:"User,omitempty"`
		ExposedPorts map[string]struct{} `json:"ExposedPorts,omitempty"`
		Env          []string            `json:"Env,omitempty"`
		Entrypoint   []string            `json:"Entrypoint,omitempty"`
		WorkingDir   string              `json:"WorkingDir,omitempty"`
		Labels       map[string]string   `json:"Labels,omitempty"`
	} `json:"config"`
	RootFS struct {
		Type    string   `json:"type"`
		DiffIDs []string `json:"diff_ids"`
	} `json:"rootfs"`
}

// entry is one file of a layer: bytes given here, or a file to read.
type entry struct {
	name string
	mode int64
	data []byte
	path string
}

// spec is a layer to build: its files.
type spec struct{ entries []entry }

// layer is a built one: where it is, and the digest of its files uncompressed,
// which is how an image's configuration names it.
type layer struct {
	descriptor
	diffID string
}

type cached struct {
	Digest string `json:"digest"`
	DiffID string `json:"diffID"`
	Size   int64  `json:"size"`
}

// layout is an OCI image layout directory being written.
type layout struct {
	dir string

	mu    sync.Mutex
	cache map[string]cached
	used  map[string]cached
}

func open(dir string) (*layout, error) {
	if err := os.MkdirAll(filepath.Join(dir, "blobs", "sha256"), 0o755); err != nil {
		return nil, err
	}
	l := &layout{dir: dir, cache: map[string]cached{}, used: map[string]cached{}}
	if b, err := os.ReadFile(filepath.Join(dir, cacheFile)); err == nil {
		// A cache that does not parse is one that is rebuilt.
		_ = json.Unmarshal(b, &l.cache)
	}
	return l, nil
}

func (l *layout) blob(digest string) string {
	return filepath.Join(l.dir, "blobs", "sha256", strings.TrimPrefix(digest, "sha256:"))
}

// held reports whether the layout already has a blob of this digest and size.
func (l *layout) held(digest string, size int64) bool {
	fi, err := os.Stat(l.blob(digest))
	return err == nil && fi.Size() == size
}

// image is what an archive holds for this machine's use: one manifest and its
// configuration.
type image struct {
	manifest manifest
	config   config
}

// adopt reads the runtime image out of an OCI archive and takes its layers into the
// layout. The archive is read twice: once for the documents, which say which blobs
// are layers, and once for those.
func (l *layout) adopt(archive string) (image, error) {
	docs := map[string][]byte{}
	var idx index
	err := walk(archive, func(name string, size int64, r io.Reader) error {
		// Documents are small; a layer is not read into memory to find that out.
		if name != indexFile && (!strings.HasPrefix(name, "blobs/sha256/") || size > 4<<20) {
			return nil
		}
		b, err := io.ReadAll(r)
		if err != nil {
			return err
		}
		if name == indexFile {
			return json.Unmarshal(b, &idx)
		}
		docs["sha256:"+filepath.Base(name)] = b
		return nil
	})
	if err != nil {
		return image{}, err
	}
	var img image
	raw, err := resolve(idx.Manifests, docs)
	if err != nil {
		return image{}, err
	}
	if err := json.Unmarshal(raw, &img.manifest); err != nil {
		return image{}, fmt.Errorf("its manifest: %w", err)
	}
	craw, ok := docs[img.manifest.Config.Digest]
	if !ok {
		return image{}, fmt.Errorf("it holds no configuration %s", img.manifest.Config.Digest)
	}
	if err := json.Unmarshal(craw, &img.config); err != nil {
		return image{}, fmt.Errorf("its configuration: %w", err)
	}
	if len(img.manifest.Layers) != len(img.config.RootFS.DiffIDs) {
		return image{}, fmt.Errorf("it names %d layers and %d diff ids", len(img.manifest.Layers), len(img.config.RootFS.DiffIDs))
	}

	want := map[string]descriptor{}
	for _, d := range img.manifest.Layers {
		if !l.held(d.Digest, d.Size) {
			want["blobs/sha256/"+strings.TrimPrefix(d.Digest, "sha256:")] = d
		}
	}
	if len(want) == 0 {
		return img, nil
	}
	err = walk(archive, func(name string, _ int64, r io.Reader) error {
		d, ok := want[name]
		if !ok {
			return nil
		}
		delete(want, name)
		return l.take(d, r)
	})
	if err != nil {
		return image{}, err
	}
	for name := range want {
		return image{}, fmt.Errorf("it names the layer %s and does not hold it", name)
	}
	return img, nil
}

// resolve finds the one image among an archive's manifests: through an index when
// the builder wrote one, and past the attestations a builder files beside an image,
// which are manifests for no platform.
func resolve(ds []descriptor, docs map[string][]byte) ([]byte, error) {
	var found [][]byte
	var look func(ds []descriptor, depth int) error
	look = func(ds []descriptor, depth int) error {
		for _, d := range ds {
			if d.Platform != nil && d.Platform.OS == "unknown" {
				continue
			}
			raw, ok := docs[d.Digest]
			if !ok {
				return fmt.Errorf("it names %s and does not hold it", d.Digest)
			}
			var probe struct {
				Manifests []descriptor `json:"manifests"`
			}
			if err := json.Unmarshal(raw, &probe); err != nil {
				return fmt.Errorf("%s: %w", d.Digest, err)
			}
			if len(probe.Manifests) == 0 {
				found = append(found, raw)
				continue
			}
			if depth > 2 {
				return errors.New("its indexes nest without end")
			}
			if err := look(probe.Manifests, depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	if err := look(ds, 0); err != nil {
		return nil, err
	}
	if len(found) != 1 {
		return nil, fmt.Errorf("it holds %d images, and exactly one is the runtime (build it for one platform)", len(found))
	}
	return found[0], nil
}

// walk calls fn for every regular file of a tar archive.
func walk(archive string, fn func(name string, size int64, r io.Reader) error) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	tr := tar.NewReader(f)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		if err := fn(filepath.ToSlash(filepath.Clean(h.Name)), h.Size, tr); err != nil {
			return err
		}
	}
}

// take writes a blob the layout is told the digest of, and refuses one that hashes
// to anything else.
func (l *layout) take(d descriptor, r io.Reader) error {
	tmp, err := os.CreateTemp(filepath.Dir(l.blob(d.Digest)), ".take-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), r)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if got := "sha256:" + hex.EncodeToString(h.Sum(nil)); got != d.Digest || n != d.Size {
		return fmt.Errorf("the layer %s is %d bytes hashing to %s", d.Digest, n, got)
	}
	return os.Rename(tmp.Name(), l.blob(d.Digest))
}

// key names a layer by what would be in it, without reading the files: each one's
// name, mode, size and modification time. The go command leaves a binary it did not
// rebuild untouched, so an unchanged app has an unchanged key.
func key(s spec) (string, error) {
	h := sha256.New()
	for _, e := range s.entries {
		if e.path == "" {
			fmt.Fprintf(h, "%s %o data %x\n", e.name, e.mode, sha256.Sum256(e.data))
			continue
		}
		fi, err := os.Stat(e.path)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%s %o file %d %d\n", e.name, e.mode, fi.Size(), fi.ModTime().UnixNano())
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// layer answers the layer a spec makes: the one the layout already holds for these
// files, or a new one. Its bytes depend on the files alone: entries in name order,
// owned by root, dated the epoch.
func (l *layout) layer(s spec) (layer, error) {
	sort.Slice(s.entries, func(i, j int) bool { return s.entries[i].name < s.entries[j].name })
	k, err := key(s)
	if err != nil {
		return layer{}, err
	}
	l.mu.Lock()
	c, ok := l.cache[k]
	l.mu.Unlock()
	if !ok || !l.held(c.Digest, c.Size) {
		if c, err = l.write(s); err != nil {
			return layer{}, err
		}
	}
	l.mu.Lock()
	l.used[k] = c
	l.mu.Unlock()
	return layer{descriptor: descriptor{MediaType: mediaLayer, Digest: c.Digest, Size: c.Size}, diffID: c.DiffID}, nil
}

func (l *layout) write(s spec) (cached, error) {
	tmp, err := os.CreateTemp(filepath.Join(l.dir, "blobs", "sha256"), ".layer-*")
	if err != nil {
		return cached{}, err
	}
	defer os.Remove(tmp.Name())
	whole, diff := sha256.New(), sha256.New()
	count := &counter{}
	zw, err := zstd.NewWriter(io.MultiWriter(tmp, whole, count),
		zstd.WithEncoderLevel(zstd.SpeedFastest),
		zstd.WithEncoderConcurrency(1),
	)
	if err != nil {
		return cached{}, err
	}
	tw := tar.NewWriter(io.MultiWriter(zw, diff))
	for _, e := range s.entries {
		if err := put(tw, e); err != nil {
			return cached{}, fmt.Errorf("%s: %w", e.name, err)
		}
	}
	if err := errors.Join(tw.Close(), zw.Close(), tmp.Close()); err != nil {
		return cached{}, err
	}
	c := cached{
		Digest: "sha256:" + hex.EncodeToString(whole.Sum(nil)),
		DiffID: "sha256:" + hex.EncodeToString(diff.Sum(nil)),
		Size:   count.n,
	}
	return c, os.Rename(tmp.Name(), l.blob(c.Digest))
}

type counter struct{ n int64 }

func (c *counter) Write(p []byte) (int, error) { c.n += int64(len(p)); return len(p), nil }

func put(tw *tar.Writer, e entry) error {
	h := &tar.Header{Typeflag: tar.TypeReg, Name: e.name, Mode: e.mode, ModTime: time.Unix(0, 0), Format: tar.FormatPAX}
	if e.path == "" {
		h.Size = int64(len(e.data))
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		_, err := tw.Write(e.data)
		return err
	}
	f, err := os.Open(e.path)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	h.Size = fi.Size()
	if err := tw.WriteHeader(h); err != nil {
		return err
	}
	// A file that grows or shrinks while it is read fails here: the header said
	// how long it is.
	_, err = io.Copy(tw, f)
	return err
}

// remember keeps the layers this run used, and only those.
func (l *layout) remember() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return replace(filepath.Join(l.dir, cacheFile), mustJSON(l.used))
}

// putJSON stores a document as a blob and answers its descriptor.
func (l *layout) putJSON(v any, media string) (descriptor, error) {
	b := mustJSON(v)
	sum := sha256.Sum256(b)
	d := descriptor{MediaType: media, Digest: "sha256:" + hex.EncodeToString(sum[:]), Size: int64(len(b))}
	return d, replace(l.blob(d.Digest), b)
}

// finish names the image in the layout's index and removes every blob it does not
// name.
func (l *layout) finish(idx index, keep []descriptor) error {
	if err := replace(filepath.Join(l.dir, layoutFile), []byte(`{"imageLayoutVersion":"1.0.0"}`)); err != nil {
		return err
	}
	if err := replace(filepath.Join(l.dir, indexFile), mustJSON(idx)); err != nil {
		return err
	}
	named := map[string]bool{}
	for _, d := range keep {
		named[strings.TrimPrefix(d.Digest, "sha256:")] = true
	}
	dir := filepath.Join(l.dir, "blobs", "sha256")
	des, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, de := range des {
		if !named[de.Name()] {
			if err := os.Remove(filepath.Join(dir, de.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// replace writes a file whole or not at all.
func replace(path string, b []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
