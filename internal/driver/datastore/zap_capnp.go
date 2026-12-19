// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package datastore

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Exact Cap'n Proto v2 / zap-proto/cpp-core interface IDs & method ordinals
// verified directly against hanzoai/datastore/src/Server/datastore.zap.h and
// zap-proto/cpp-core/c++/src/zap/rpc.zap.h.
const (
	ifaceIDDatastore         uint64 = 0xee0e33b15763bd12
	ifaceIDBatchInsertStream uint64 = 0xd76718b52aec0ec2
	ifaceIDQueryResultStream uint64 = 0xf3748a7cf0f383eb

	methodDSInsert              uint16 = 0
	methodDSExecQuery           uint16 = 1
	methodDSAuthenticate        uint16 = 2
	methodDSOpenInsertStream    uint16 = 3
	methodDSInsertColumnarBatch uint16 = 4
	methodDSStreamQuery         uint16 = 5

	methodInsertStreamPushBatch uint16 = 0
	methodInsertStreamFinish    uint16 = 1

	methodQueryStreamNextChunk uint16 = 0
	methodQueryStreamCancel    uint16 = 1

	defaultQueryChunkBytes uint32 = 1048576

	// rpc.zap Message::Which union tags.
	rpcMsgUnimplemented uint16 = 0
	rpcMsgAbort         uint16 = 1
	rpcMsgCall          uint16 = 2
	rpcMsgReturn        uint16 = 3
	rpcMsgFinish        uint16 = 4
	rpcMsgResolve       uint16 = 5
	rpcMsgRelease       uint16 = 6
	rpcMsgBootstrap     uint16 = 8

	// rpc.zap Return::Which union tags.
	rpcRetResults   uint16 = 0
	rpcRetException uint16 = 1
	rpcRetCanceled  uint16 = 2

	// rpc.zap MessageTarget::Which union tags.
	rpcTargetImportedCap uint16 = 0

	// rpc.zap CapDescriptor::Which union tags.
	rpcCapNone           uint16 = 0
	rpcCapSenderHosted   uint16 = 1
	rpcCapSenderPromise  uint16 = 2
	rpcCapReceiverHosted uint16 = 3

	maxCapnpSegments = 512
	maxCapnpBytes    = 64 << 20 // 64 MiB frame bound
)

// ---------------------------------------------------------------------------
// Single-segment Cap'n Proto message builder (little-endian, 8-byte words)
// ---------------------------------------------------------------------------

type capnpBuilder struct {
	words []uint64
}

func newCapnpBuilder(capWords int) *capnpBuilder {
	return &capnpBuilder{words: make([]uint64, 1, max(capWords, 8))} // word 0 is root pointer
}

func (b *capnpBuilder) allocWords(n int) int {
	off := len(b.words)
	if n > 0 {
		b.words = append(b.words, make([]uint64, n)...)
	}
	return off
}

type capnpStructBuilder struct {
	b         *capnpBuilder
	wordOff   int
	dataWords int
	ptrWords  int
}

func (b *capnpBuilder) initRootStruct(dataWords, ptrWords int) capnpStructBuilder {
	return b.initStructAt(0, dataWords, ptrWords)
}

func (b *capnpBuilder) initStructAt(ptrWord, dataWords, ptrWords int) capnpStructBuilder {
	target := b.allocWords(dataWords + ptrWords)
	rel := int32(target - (ptrWord + 1))
	b.words[ptrWord] = encodeStructPtr(rel, uint16(dataWords), uint16(ptrWords))
	return capnpStructBuilder{
		b:         b,
		wordOff:   target,
		dataWords: dataWords,
		ptrWords:  ptrWords,
	}
}

func encodeStructPtr(rel int32, dataWords, ptrWords uint16) uint64 {
	return (uint64(uint32(rel)&0x3fffffff) << 2) | (uint64(dataWords) << 32) | (uint64(ptrWords) << 48)
}

func encodeListPtr(rel int32, elemSize uint8, count uint32) uint64 {
	return 1 | (uint64(uint32(rel)&0x3fffffff) << 2) | (uint64(elemSize&0x7) << 32) | (uint64(count&0x1fffffff) << 35)
}

func encodeCapPtr(idx uint32) uint64 {
	return 3 | (uint64(idx) << 32)
}

func (s capnpStructBuilder) setUint16(byteOff int, v uint16) {
	w := s.wordOff + byteOff/8
	shift := uint((byteOff % 8) * 8)
	s.b.words[w] = (s.b.words[w] &^ (uint64(0xffff) << shift)) | (uint64(v) << shift)
}

func (s capnpStructBuilder) setUint32(byteOff int, v uint32) {
	w := s.wordOff + byteOff/8
	shift := uint((byteOff % 8) * 8)
	s.b.words[w] = (s.b.words[w] &^ (uint64(0xffffffff) << shift)) | (uint64(v) << shift)
}

func (s capnpStructBuilder) setUint64(byteOff int, v uint64) {
	s.b.words[s.wordOff+byteOff/8] = v
}

func (s capnpStructBuilder) setBit(bitOff int, v bool) {
	w := s.wordOff + bitOff/64
	bit := uint64(1) << uint(bitOff%64)
	if v {
		s.b.words[w] |= bit
	} else {
		s.b.words[w] &^= bit
	}
}

func (s capnpStructBuilder) ptrWord(idx int) int {
	return s.wordOff + s.dataWords + idx
}

func (s capnpStructBuilder) initStruct(ptrIdx, dataWords, ptrWords int) capnpStructBuilder {
	return s.b.initStructAt(s.ptrWord(ptrIdx), dataWords, ptrWords)
}

func (s capnpStructBuilder) setCapPtr(ptrIdx int, capIdx uint32) {
	s.b.words[s.ptrWord(ptrIdx)] = encodeCapPtr(capIdx)
}

func (s capnpStructBuilder) setText(ptrIdx int, text string) {
	if text == "" {
		return
	}
	n := len(text) + 1 // NUL-terminated per Cap'n Proto Text spec
	wordCount := (n + 7) / 8
	target := s.b.allocWords(wordCount)
	ptrW := s.ptrWord(ptrIdx)
	rel := int32(target - (ptrW + 1))
	s.b.words[ptrW] = encodeListPtr(rel, 2, uint32(n))
	writeBytesIntoWords(s.b.words[target:target+wordCount], []byte(text))
}

func (s capnpStructBuilder) setData(ptrIdx int, data []byte) {
	if len(data) == 0 {
		return
	}
	wordCount := (len(data) + 7) / 8
	target := s.b.allocWords(wordCount)
	ptrW := s.ptrWord(ptrIdx)
	rel := int32(target - (ptrW + 1))
	s.b.words[ptrW] = encodeListPtr(rel, 2, uint32(len(data)))
	writeBytesIntoWords(s.b.words[target:target+wordCount], data)
}

func (s capnpStructBuilder) initStructList(ptrIdx, count, elemDataWords, elemPtrWords int) []capnpStructBuilder {
	if count == 0 {
		return nil
	}
	stride := elemDataWords + elemPtrWords
	totalElemWords := count * stride
	tagWord := s.b.allocWords(1 + totalElemWords)
	ptrW := s.ptrWord(ptrIdx)
	rel := int32(tagWord - (ptrW + 1))
	s.b.words[ptrW] = encodeListPtr(rel, 7, uint32(totalElemWords))
	// Composite tag word: struct pointer with offset field = element count.
	s.b.words[tagWord] = encodeStructPtr(int32(count), uint16(elemDataWords), uint16(elemPtrWords))
	out := make([]capnpStructBuilder, count)
	for i := range count {
		out[i] = capnpStructBuilder{
			b:         s.b,
			wordOff:   tagWord + 1 + i*stride,
			dataWords: elemDataWords,
			ptrWords:  elemPtrWords,
		}
	}
	return out
}

func writeBytesIntoWords(dst []uint64, src []byte) {
	for i := 0; i < len(src); i += 8 {
		var w uint64
		end := min(i+8, len(src))
		for j := i; j < end; j++ {
			w |= uint64(src[j]) << uint((j-i)*8)
		}
		dst[i/8] = w
	}
}

// marshalFramed writes standard Cap'n Proto single-segment stream framing:
// [uint32(0)][uint32(wordCount)][words...]
func (b *capnpBuilder) marshalFramed() []byte {
	out := make([]byte, 8+len(b.words)*8)
	binary.LittleEndian.PutUint32(out[0:4], 0) // 1 segment => segCount - 1 = 0
	binary.LittleEndian.PutUint32(out[4:8], uint32(len(b.words)))
	for i, w := range b.words {
		binary.LittleEndian.PutUint64(out[8+i*8:16+i*8], w)
	}
	return out
}

// ---------------------------------------------------------------------------
// Multi-segment Cap'n Proto message reader (supports far / double-far ptrs)
// ---------------------------------------------------------------------------

type capnpMessage struct {
	segments [][]byte
}

func readCapnpMessage(r io.Reader) (*capnpMessage, error) {
	var hdr [8]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	segCount := uint64(binary.LittleEndian.Uint32(hdr[0:4])) + 1
	if segCount == 0 || segCount > maxCapnpSegments {
		return nil, fmt.Errorf("datastore zap: invalid segment count %d", segCount)
	}
	segWords := make([]uint32, segCount)
	segWords[0] = binary.LittleEndian.Uint32(hdr[4:8])

	if segCount > 1 {
		extraU32 := segCount - 1
		if segCount%2 == 0 {
			extraU32++ // 4-byte padding for even segment count
		}
		extra := make([]byte, extraU32*4)
		if _, err := io.ReadFull(r, extra); err != nil {
			return nil, err
		}
		for i := uint64(1); i < segCount; i++ {
			segWords[i] = binary.LittleEndian.Uint32(extra[(i-1)*4 : i*4])
		}
	}

	var totalBytes uint64
	for _, w := range segWords {
		totalBytes += uint64(w) * 8
		if totalBytes > maxCapnpBytes {
			return nil, fmt.Errorf("datastore zap: message exceeds %d bytes", maxCapnpBytes)
		}
	}

	segs := make([][]byte, segCount)
	for i, w := range segWords {
		n := uint64(w) * 8
		buf := make([]byte, n)
		if n > 0 {
			if _, err := io.ReadFull(r, buf); err != nil {
				return nil, err
			}
		}
		segs[i] = buf
	}
	return &capnpMessage{segments: segs}, nil
}

type capnpPtrLoc struct {
	seg  int
	word int
}

type capnpStructReader struct {
	m         *capnpMessage
	seg       int
	wordOff   int
	dataWords int
	ptrWords  int
}

func (m *capnpMessage) readWord(seg, word int) (uint64, bool) {
	if seg < 0 || seg >= len(m.segments) {
		return 0, false
	}
	off := word * 8
	if off < 0 || off+8 > len(m.segments[seg]) {
		return 0, false
	}
	return binary.LittleEndian.Uint64(m.segments[seg][off : off+8]), true
}

func (m *capnpMessage) resolvePtr(seg, ptrWord int) (raw uint64, targetSeg, targetWord int, ok bool) {
	w, ok := m.readWord(seg, ptrWord)
	if !ok || w == 0 {
		return 0, 0, 0, false
	}
	kind := w & 3
	if kind != 2 { // not far pointer
		rel := int32(w) >> 2 // arithmetic right shift sign-extends 30-bit offset
		return w, seg, ptrWord + 1 + int(rel), true
	}
	// Far pointer.
	doubleFar := (w & 4) != 0
	padOff := int((w >> 3) & 0x1fffffff)
	padSeg := int(w >> 32)
	if !doubleFar {
		padWord, ok := m.readWord(padSeg, padOff)
		if !ok || padWord == 0 {
			return 0, 0, 0, false
		}
		rel := int32(padWord) >> 2
		return padWord, padSeg, padOff + 1 + int(rel), true
	}
	// Double-far pointer: word 0 is far pointer to content, word 1 is tag word.
	far2, ok := m.readWord(padSeg, padOff)
	if !ok || (far2&3) != 2 {
		return 0, 0, 0, false
	}
	tag, ok := m.readWord(padSeg, padOff+1)
	if !ok {
		return 0, 0, 0, false
	}
	contentOff := int((far2 >> 3) & 0x1fffffff)
	contentSeg := int(far2 >> 32)
	return tag, contentSeg, contentOff, true
}

func (m *capnpMessage) rootStruct() (capnpStructReader, bool) {
	return m.readStructAt(0, 0)
}

func (m *capnpMessage) readStructAt(seg, ptrWord int) (capnpStructReader, bool) {
	raw, tSeg, tWord, ok := m.resolvePtr(seg, ptrWord)
	if !ok || (raw&3) != 0 {
		return capnpStructReader{}, false
	}
	dw := int(uint16(raw >> 32))
	pw := int(uint16(raw >> 48))
	if tSeg < 0 || tSeg >= len(m.segments) || tWord < 0 || (tWord+dw+pw)*8 > len(m.segments[tSeg]) {
		return capnpStructReader{}, false
	}
	return capnpStructReader{m: m, seg: tSeg, wordOff: tWord, dataWords: dw, ptrWords: pw}, true
}

func (s capnpStructReader) dataBytes() []byte {
	if s.m == nil || s.dataWords == 0 {
		return nil
	}
	start := s.wordOff * 8
	end := start + s.dataWords*8
	if start < 0 || end > len(s.m.segments[s.seg]) {
		return nil
	}
	return s.m.segments[s.seg][start:end]
}

func (s capnpStructReader) uint16(byteOff int) uint16 {
	d := s.dataBytes()
	if byteOff+2 > len(d) {
		return 0
	}
	return binary.LittleEndian.Uint16(d[byteOff : byteOff+2])
}

func (s capnpStructReader) uint32(byteOff int) uint32 {
	d := s.dataBytes()
	if byteOff+4 > len(d) {
		return 0
	}
	return binary.LittleEndian.Uint32(d[byteOff : byteOff+4])
}

func (s capnpStructReader) uint64(byteOff int) uint64 {
	d := s.dataBytes()
	if byteOff+8 > len(d) {
		return 0
	}
	return binary.LittleEndian.Uint64(d[byteOff : byteOff+8])
}

func (s capnpStructReader) bit(bitOff int) bool {
	d := s.dataBytes()
	byteOff := bitOff / 8
	if byteOff >= len(d) {
		return false
	}
	return (d[byteOff] & (1 << uint(bitOff%8))) != 0
}

func (s capnpStructReader) ptrLoc(idx int) (capnpPtrLoc, bool) {
	if s.m == nil || idx < 0 || idx >= s.ptrWords {
		return capnpPtrLoc{}, false
	}
	return capnpPtrLoc{seg: s.seg, word: s.wordOff + s.dataWords + idx}, true
}

func (s capnpStructReader) getStruct(ptrIdx int) (capnpStructReader, bool) {
	loc, ok := s.ptrLoc(ptrIdx)
	if !ok {
		return capnpStructReader{}, false
	}
	return s.m.readStructAt(loc.seg, loc.word)
}

func (s capnpStructReader) getCapIdx(ptrIdx int) (uint32, bool) {
	loc, ok := s.ptrLoc(ptrIdx)
	if !ok {
		return 0, false
	}
	w, ok := s.m.readWord(loc.seg, loc.word)
	if !ok || (w&3) != 3 {
		return 0, false
	}
	return uint32(w >> 32), true
}

func (s capnpStructReader) getData(ptrIdx int) []byte {
	loc, ok := s.ptrLoc(ptrIdx)
	if !ok {
		return nil
	}
	raw, tSeg, tWord, ok := s.m.resolvePtr(loc.seg, loc.word)
	if !ok || (raw&3) != 1 {
		return nil
	}
	elemSize := (raw >> 32) & 0x7
	count := int((raw >> 35) & 0x1fffffff)
	if elemSize != 2 || count == 0 {
		return nil
	}
	start := tWord * 8
	if tSeg < 0 || tSeg >= len(s.m.segments) || start < 0 || start+count > len(s.m.segments[tSeg]) {
		return nil
	}
	out := make([]byte, count)
	copy(out, s.m.segments[tSeg][start:start+count])
	return out
}

func (s capnpStructReader) getText(ptrIdx int) string {
	b := s.getData(ptrIdx)
	if len(b) == 0 {
		return ""
	}
	if b[len(b)-1] == 0 {
		b = b[:len(b)-1]
	}
	return string(b)
}

func (s capnpStructReader) getStructList(ptrIdx int) []capnpStructReader {
	loc, ok := s.ptrLoc(ptrIdx)
	if !ok {
		return nil
	}
	raw, tSeg, tWord, ok := s.m.resolvePtr(loc.seg, loc.word)
	if !ok || (raw&3) != 1 {
		return nil
	}
	elemSize := (raw >> 32) & 0x7
	if elemSize != 7 {
		return nil
	}
	tag, ok := s.m.readWord(tSeg, tWord)
	if !ok || (tag&3) != 0 {
		return nil
	}
	count := int((tag >> 2) & 0x3fffffff)
	dw := int(uint16(tag >> 32))
	pw := int(uint16(tag >> 48))
	stride := dw + pw
	if count == 0 || tSeg < 0 || tSeg >= len(s.m.segments) {
		return nil
	}
	if (tWord+1+count*stride)*8 > len(s.m.segments[tSeg]) {
		return nil
	}
	out := make([]capnpStructReader, count)
	for i := range count {
		out[i] = capnpStructReader{
			m:         s.m,
			seg:       tSeg,
			wordOff:   tWord + 1 + i*stride,
			dataWords: dw,
			ptrWords:  pw,
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// RPC message builders (Bootstrap, Call, Finish, Release)
// ---------------------------------------------------------------------------

func encodeBootstrapMessage(questionID uint32) []byte {
	b := newCapnpBuilder(8)
	msg := b.initRootStruct(1, 1)
	msg.setUint16(0, rpcMsgBootstrap)
	bs := msg.initStruct(0, 1, 1)
	bs.setUint32(0, questionID)
	return b.marshalFramed()
}

func encodeFinishMessage(questionID uint32, releaseResultCaps bool) []byte {
	b := newCapnpBuilder(6)
	msg := b.initRootStruct(1, 1)
	msg.setUint16(0, rpcMsgFinish)
	fin := msg.initStruct(0, 1, 0)
	fin.setUint32(0, questionID)
	// Finish.releaseResultCaps default is true (XOR 1 on wire).
	fin.setBit(32, !releaseResultCaps)
	// Finish.requireEarlyCancellationWorkaround default is true -> wire bit 33 = 0.
	return b.marshalFramed()
}

func encodeReleaseMessage(exportID, refCount uint32) []byte {
	b := newCapnpBuilder(6)
	msg := b.initRootStruct(1, 1)
	msg.setUint16(0, rpcMsgRelease)
	rel := msg.initStruct(0, 1, 0)
	rel.setUint32(0, exportID)
	rel.setUint32(4, refCount)
	return b.marshalFramed()
}

func encodeCallMessage(
	questionID uint32,
	importedCap uint32,
	interfaceID uint64,
	methodID uint16,
	noPipelining bool,
	writeParams func(payload capnpStructBuilder),
) []byte {
	b := newCapnpBuilder(32)
	msg := b.initRootStruct(1, 1)
	msg.setUint16(0, rpcMsgCall)

	call := msg.initStruct(0, 3, 3)
	call.setUint32(0, questionID)
	call.setUint16(4, methodID)
	call.setUint16(6, 0) // sendResultsTo = caller
	call.setUint64(8, interfaceID)
	call.setBit(129, noPipelining)

	target := call.initStruct(0, 1, 1)
	target.setUint32(0, importedCap)
	target.setUint16(4, rpcTargetImportedCap)

	payload := call.initStruct(1, 0, 2)
	if writeParams != nil {
		writeParams(payload)
	}
	return b.marshalFramed()
}

// ---------------------------------------------------------------------------
// datastore.zap struct encoders
// ---------------------------------------------------------------------------

// ZAPAuthCredentials carries per-call or session-scoped Datastore credentials.
type ZAPAuthCredentials struct {
	User     string
	Password string
	Token    string
	Database string
}

// ColumnChunk is one typed column slice in a columnar batch ingest frame.
type ColumnChunk struct {
	Name string
	Type string
	Data []byte
}

// ColumnarBatch is the columnar batch payload for Datastore.insertColumnarBatch
// and BatchInsertStream.pushBatch.
type ColumnarBatch struct {
	Database string
	Table    string
	Format   string
	RowCount uint64
	Columns  []ColumnChunk
	Payload  []byte
	Auth     ZAPAuthCredentials
}

func writeAuthCredentials(dst capnpStructBuilder, auth ZAPAuthCredentials) {
	dst.setText(0, auth.User)
	dst.setText(1, auth.Password)
	dst.setText(2, auth.Token)
	dst.setText(3, auth.Database)
}

func writeColumnarBatch(dst capnpStructBuilder, batch ColumnarBatch) {
	dst.setUint64(0, batch.RowCount)
	dst.setText(0, batch.Database)
	dst.setText(1, batch.Table)
	dst.setText(2, batch.Format)
	if len(batch.Columns) > 0 {
		cols := dst.initStructList(3, len(batch.Columns), 0, 3)
		for i, col := range batch.Columns {
			cols[i].setText(0, col.Name)
			cols[i].setText(1, col.Type)
			cols[i].setData(2, col.Data)
		}
	}
	dst.setData(4, batch.Payload)
	if batch.Auth != (ZAPAuthCredentials{}) {
		writeAuthCredentials(dst.initStruct(5, 0, 4), batch.Auth)
	}
}

// ---------------------------------------------------------------------------
// RPC return decoding
// ---------------------------------------------------------------------------

type rpcReturn struct {
	answerID       uint32
	noFinishNeeded bool
	which          uint16
	results        capnpStructReader // Payload struct when which == rpcRetResults
	errText        string            // Exception.reason when which == rpcRetException
}

func decodeRPCMessage(m *capnpMessage) (which uint16, ret rpcReturn, abortReason string, err error) {
	root, ok := m.rootStruct()
	if !ok {
		return 0, rpcReturn{}, "", errors.New("datastore zap: empty RPC message")
	}
	which = root.uint16(0)
	switch which {
	case rpcMsgReturn:
		r, ok := root.getStruct(0)
		if !ok {
			return which, rpcReturn{}, "", errors.New("datastore zap: malformed Return message")
		}
		ret.answerID = r.uint32(0)
		ret.noFinishNeeded = r.bit(33)
		ret.which = r.uint16(6)
		switch ret.which {
		case rpcRetResults:
			ret.results, _ = r.getStruct(0)
		case rpcRetException:
			if ex, ok := r.getStruct(0); ok {
				ret.errText = ex.getText(0)
			}
			if ret.errText == "" {
				ret.errText = "remote ZAP exception"
			}
		case rpcRetCanceled:
			ret.errText = "remote ZAP call canceled"
		default:
			ret.errText = fmt.Sprintf("unsupported Return union tag %d", ret.which)
		}
		return which, ret, "", nil

	case rpcMsgAbort:
		if ex, ok := root.getStruct(0); ok {
			abortReason = ex.getText(0)
		}
		if abortReason == "" {
			abortReason = "remote ZAP peer aborted connection"
		}
		return which, rpcReturn{}, abortReason, nil

	default:
		return which, rpcReturn{}, "", nil
	}
}

func resolveExportedCapFromPayload(payload capnpStructReader, capIdx uint32) (uint32, error) {
	caps := payload.getStructList(1)
	if int(capIdx) >= len(caps) {
		return 0, fmt.Errorf("datastore zap: capability index %d out of capTable bounds (%d)", capIdx, len(caps))
	}
	desc := caps[capIdx]
	switch desc.uint16(0) {
	case rpcCapSenderHosted, rpcCapSenderPromise:
		return desc.uint32(4), nil
	default:
		return 0, fmt.Errorf("datastore zap: unexpected CapDescriptor kind %d", desc.uint16(0))
	}
}
