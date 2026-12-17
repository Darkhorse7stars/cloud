package postgres

// wire.go — the messages of the "sql" service on a child's session to the host.
//
// Every message is one ZAP object: an op, a sequence number, a count, one text and one
// byte string. What the text and the bytes mean depends on the op. Query arguments and
// result rows are the values database/sql speaks (nil, int64, float64, bool, string,
// []byte, time.Time), each written as a tag and its bytes.

import (
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	zap "zap-proto.io/go"
)

// Ops a child sends.
const (
	opConn       byte = iota + 1 // open: a connection of kind n for the schema in text
	opExec                       // text is the statement, blob its arguments
	opQuery                      // text is the statement, blob its arguments
	opBegin                      // n is the isolation level, blob[0] is 1 for read-only
	opCommit                     //
	opRollback                   //
	opCancel                     // seq names the request to stop
	opEnsure                     // text is "namespace\x00subsystem"
	opState                      // text is "namespace\x00subsystem"
	opExists                     // text is "namespace\x00subsystem"
	opStores                     // text is the subsystem
	opSubsystems                 // text is the namespace
	opLease                      // text is "namespace\x00subsystem\x00holder", n the ttl in seconds
	opUnlease                    // text is the holder
)

// Ops the host answers with.
const (
	opOK    byte = iota + 64 // n is a result (rows affected, a flag, a count)
	opErr                    // text is "SQLSTATE\x00message"
	opCols                   // blob is the column names and type names
	opRows                   // n rows, blob their values
	opDone                   //
	opNames                  // blob is a list of strings
)

// connection kinds
const (
	kindStore int64 = iota + 1 // statements run with the store's schema as search_path
	kindLock                   // advisory-lock statements only, on one connection held to the end
)

const (
	msgOpOff   = 0
	msgSeqOff  = 4
	msgNOff    = 8
	msgTextOff = 16
	msgBlobOff = 24
	msgRefOff  = 32
	msgSize    = 40
)

type msg struct {
	op   byte
	seq  uint32
	n    int64
	text string
	blob []byte
	ref  string // the request the statement serves, or "system:" and a grant's name
}

func (m msg) bytes() []byte {
	b := zap.NewBuilder(zap.HeaderSize + msgSize + len(m.text) + len(m.blob) + 32)
	ob := b.StartObject(msgSize)
	ob.SetUint8(msgOpOff, m.op)
	ob.SetUint32(msgSeqOff, m.seq)
	ob.SetInt64(msgNOff, m.n)
	ob.SetText(msgTextOff, m.text)
	if len(m.blob) > 0 {
		ob.SetBytes(msgBlobOff, m.blob)
	}
	if m.ref != "" {
		ob.SetText(msgRefOff, m.ref)
	}
	ob.FinishAsRoot()
	return b.Finish()
}

func parseMsg(data []byte) (msg, error) {
	z, err := zap.Parse(data)
	if err != nil {
		return msg{}, fmt.Errorf("postgres: sql message: %w", err)
	}
	o := z.Root()
	return msg{
		op:   o.Uint8(msgOpOff),
		seq:  o.Uint32(msgSeqOff),
		n:    o.Int64(msgNOff),
		text: strings.Clone(o.Text(msgTextOff)),
		blob: append([]byte(nil), o.Bytes(msgBlobOff)...),
		ref:  strings.Clone(o.Text(msgRefOff)),
	}, nil
}

const (
	tagNil byte = iota
	tagInt
	tagFloat
	tagBool
	tagString
	tagBytes
	tagTime
)

func appendValue(b []byte, v driver.Value) ([]byte, error) {
	switch x := v.(type) {
	case nil:
		return append(b, tagNil), nil
	case int64:
		return binary.BigEndian.AppendUint64(append(b, tagInt), uint64(x)), nil
	case float64:
		return binary.BigEndian.AppendUint64(append(b, tagFloat), math.Float64bits(x)), nil
	case bool:
		if x {
			return append(b, tagBool, 1), nil
		}
		return append(b, tagBool, 0), nil
	case string:
		return append(binary.BigEndian.AppendUint32(append(b, tagString), uint32(len(x))), x...), nil
	case []byte:
		return append(binary.BigEndian.AppendUint32(append(b, tagBytes), uint32(len(x))), x...), nil
	case time.Time:
		t, err := x.MarshalBinary()
		if err != nil {
			return nil, err
		}
		return append(append(b, tagTime, byte(len(t))), t...), nil
	}
	return nil, fmt.Errorf("postgres: a value of type %T cannot cross the session", v)
}

var errShort = errors.New("postgres: a value is cut short")

func readValue(b []byte) (driver.Value, []byte, error) {
	if len(b) == 0 {
		return nil, nil, errShort
	}
	tag, b := b[0], b[1:]
	switch tag {
	case tagNil:
		return nil, b, nil
	case tagInt:
		if len(b) < 8 {
			return nil, nil, errShort
		}
		return int64(binary.BigEndian.Uint64(b)), b[8:], nil
	case tagFloat:
		if len(b) < 8 {
			return nil, nil, errShort
		}
		return math.Float64frombits(binary.BigEndian.Uint64(b)), b[8:], nil
	case tagBool:
		if len(b) < 1 {
			return nil, nil, errShort
		}
		return b[0] == 1, b[1:], nil
	case tagString, tagBytes:
		if len(b) < 4 {
			return nil, nil, errShort
		}
		n := int(binary.BigEndian.Uint32(b))
		if len(b) < 4+n {
			return nil, nil, errShort
		}
		raw := b[4 : 4+n]
		if tag == tagString {
			return string(raw), b[4+n:], nil
		}
		return append([]byte(nil), raw...), b[4+n:], nil
	case tagTime:
		if len(b) < 1 || len(b) < 1+int(b[0]) {
			return nil, nil, errShort
		}
		n := int(b[0])
		var t time.Time
		if err := t.UnmarshalBinary(b[1 : 1+n]); err != nil {
			return nil, nil, err
		}
		return t, b[1+n:], nil
	}
	return nil, nil, fmt.Errorf("postgres: unknown value tag %d", tag)
}

func appendNamed(b []byte, args []driver.NamedValue) ([]byte, error) {
	b = binary.BigEndian.AppendUint32(b, uint32(len(args)))
	var err error
	for _, a := range args {
		if b, err = appendValue(b, a.Value); err != nil {
			return nil, err
		}
	}
	return b, nil
}

func readValues(b []byte) ([]driver.Value, error) {
	if len(b) < 4 {
		return nil, errShort
	}
	n := int(binary.BigEndian.Uint32(b))
	b = b[4:]
	out := make([]driver.Value, 0, min(n, 1024))
	for i := 0; i < n; i++ {
		v, rest, err := readValue(b)
		if err != nil {
			return nil, err
		}
		out, b = append(out, v), rest
	}
	return out, nil
}

func appendStrings(b []byte, ss []string) []byte {
	b = binary.BigEndian.AppendUint32(b, uint32(len(ss)))
	for _, s := range ss {
		b = append(binary.BigEndian.AppendUint32(b, uint32(len(s))), s...)
	}
	return b
}

func readStrings(b []byte) ([]string, error) {
	if len(b) < 4 {
		return nil, errShort
	}
	n := int(binary.BigEndian.Uint32(b))
	b = b[4:]
	out := make([]string, 0, min(n, 1024))
	for i := 0; i < n; i++ {
		if len(b) < 4 {
			return nil, errShort
		}
		l := int(binary.BigEndian.Uint32(b))
		if len(b) < 4+l {
			return nil, errShort
		}
		out = append(out, string(b[4:4+l]))
		b = b[4+l:]
	}
	return out, nil
}

// remoteError is a statement's failure as the server stated it.
type remoteError struct{ state, message string }

func (e *remoteError) Error() string    { return e.message }
func (e *remoteError) SQLState() string { return e.state }

func errMsg(err error) msg {
	state := ""
	var s interface{ SQLState() string }
	if errors.As(err, &s) {
		state = s.SQLState()
	}
	return msg{op: opErr, text: state + "\x00" + err.Error()}
}

func parseErr(m msg) error {
	state, text, _ := strings.Cut(m.text, "\x00")
	return &remoteError{state: state, message: text}
}
