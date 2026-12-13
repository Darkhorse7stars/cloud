package captable

import (
	"bytes"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/cloud/goja"
	"hanzo.ai/cloud/sdk/dialect"
)

// newID generates a collision-resistant 128-bit identifier prefixed with 'c',
// failing closed if the OS CSPRNG is unavailable.
func newID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("captable: crypto/rand unavailable: %w", err)
	}
	return "c" + hex.EncodeToString(b[:]), nil
}

// todayUTC returns the current UTC calendar date as YYYY-MM-DD.
func todayUTC() string {
	return time.Now().UTC().Format("2006-01-02")
}

// normalizeBody converts any Go value (including typed structs, []map[string]any,
// or primitives from direct in-process Dispatch callers) into canonical decoded
// JSON values using json.Number so integer and floating-point precision and
// exact decimal formatting are preserved.
func normalizeBody(body any) (any, error) {
	if body == nil {
		return nil, nil
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("captable: encode body: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out any
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("captable: decode body: %w", err)
	}
	return out, nil
}

// asObj returns body as a JSON object map, or an empty map if body is nil or
// not an object (array, scalar, etc.).
func asObj(body any) map[string]any {
	if m, ok := body.(map[string]any); ok && m != nil {
		return m
	}
	return map[string]any{}
}

// validationError accumulates field validation messages.
type validator struct {
	errs []string
}

func (v *validator) add(msg string) {
	v.errs = append(v.errs, msg)
}

func (v *validator) ok() bool {
	return len(v.errs) == 0
}

// reqString requires a non-empty JSON string value for key. Non-string scalars
// (numbers, booleans, null, objects, arrays) are rejected.
func (v *validator) reqString(obj map[string]any, key string) string {
	raw, ok := obj[key]
	if !ok || raw == nil {
		v.add(key + " is required")
		return ""
	}
	s, ok := raw.(string)
	if !ok {
		v.add(key + " must be a string")
		return ""
	}
	if strings.TrimSpace(s) == "" {
		v.add(key + " is required")
		return ""
	}
	return s
}

// reqEmail requires a non-empty string with a valid basic email shape (local@domain).
func (v *validator) reqEmail(obj map[string]any, key string) string {
	s := strings.TrimSpace(v.reqString(obj, key))
	if s == "" {
		return ""
	}
	at := strings.IndexByte(s, '@')
	if at <= 0 || at >= len(s)-1 || strings.ContainsAny(s, " \t\r\n") {
		v.add(key + " must be a valid email address")
		return ""
	}
	return s
}

// oneOf requires a string value matching one of the allowed options.
func (v *validator) oneOf(obj map[string]any, key string, allowed ...string) string {
	s := v.reqString(obj, key)
	if s == "" {
		return ""
	}
	if !slices.Contains(allowed, s) {
		v.add(fmt.Sprintf("%s must be one of %s", key, strings.Join(allowed, ", ")))
		return ""
	}
	return s
}

// optOneOf returns def if key is absent, null, or empty; otherwise requires a
// string matching one of allowed.
func (v *validator) optOneOf(obj map[string]any, key, def string, allowed ...string) string {
	raw, ok := obj[key]
	if !ok || raw == nil {
		return def
	}
	s, ok := raw.(string)
	if !ok {
		v.add(key + " must be a string")
		return def
	}
	if strings.TrimSpace(s) == "" {
		return def
	}
	if !slices.Contains(allowed, s) {
		v.add(fmt.Sprintf("%s must be one of %s", key, strings.Join(allowed, ", ")))
		return def
	}
	return s
}

// scalarToString coerces a JSON scalar (string, number, bool) to its text
// representation. Returns ("", false) for nil or composite values.
func scalarToString(raw any) (string, bool) {
	switch val := raw.(type) {
	case nil:
		return "", false
	case string:
		return val, true
	case json.Number:
		return val.String(), true
	case float64:
		if math.IsNaN(val) || math.IsInf(val, 0) {
			return "", false
		}
		return strconv.FormatFloat(val, 'f', -1, 64), true
	case int64:
		return strconv.FormatInt(val, 10), true
	case int:
		return strconv.Itoa(val), true
	case bool:
		return strconv.FormatBool(val), true
	default:
		return "", false
	}
}

// optString coerces an optional JSON scalar to a string, returning "" when
// absent, null, or empty.
func optString(obj map[string]any, key string) string {
	raw, ok := obj[key]
	if !ok || raw == nil {
		return ""
	}
	s, ok := scalarToString(raw)
	if !ok {
		return ""
	}
	return s
}

// optNullableString coerces an optional JSON scalar to *string, returning nil
// when absent, null, or empty.
func optNullableString(obj map[string]any, key string) *string {
	s := optString(obj, key)
	if s == "" {
		return nil
	}
	return &s
}

// reqDateString requires a non-empty date string (accepting strings or numeric
// scalars coerced to text, stored unparsed).
func (v *validator) reqDateString(obj map[string]any, key string) string {
	raw, ok := obj[key]
	if !ok || raw == nil {
		v.add(key + " is required")
		return ""
	}
	switch val := raw.(type) {
	case string:
		if strings.TrimSpace(val) == "" {
			v.add(key + " is required")
			return ""
		}
		return val
	case json.Number, float64, int64, int:
		s, ok := scalarToString(val)
		if !ok || strings.TrimSpace(s) == "" {
			v.add(key + " is required")
			return ""
		}
		return s
	default:
		v.add(key + " must be a date string")
		return ""
	}
}

// optDateString coerces an optional date scalar to *string, returning nil when
// absent, null, or empty.
func optDateString(obj map[string]any, key string) *string {
	return optNullableString(obj, key)
}

// parseFloat coerces a JSON number or numeric string to a finite float64.
func parseFloat(raw any) (float64, bool) {
	switch val := raw.(type) {
	case json.Number:
		f, err := val.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	case float64:
		if math.IsNaN(val) || math.IsInf(val, 0) {
			return 0, false
		}
		return val, true
	case int64:
		return float64(val), true
	case int:
		return float64(val), true
	case string:
		s := strings.TrimSpace(val)
		if s == "" {
			return 0, false
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
}

// parseInt coerces a JSON number or numeric string to an exact int64.
func parseInt(raw any) (int64, bool) {
	switch val := raw.(type) {
	case json.Number:
		if i, err := val.Int64(); err == nil {
			return i, true
		}
		f, err := val.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f {
			return 0, false
		}
		return int64(f), true
	case int64:
		return val, true
	case int:
		return int64(val), true
	case float64:
		if math.IsNaN(val) || math.IsInf(val, 0) || math.Trunc(val) != val {
			return 0, false
		}
		return int64(val), true
	case string:
		s := strings.TrimSpace(val)
		if s == "" {
			return 0, false
		}
		if i, err := strconv.ParseInt(s, 10, 64); err == nil {
			return i, true
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f {
			return 0, false
		}
		return int64(f), true
	default:
		return 0, false
	}
}

// reqNum requires a finite number (or numeric string) >= min.
func (v *validator) reqNum(obj map[string]any, key string, min float64, strictPositive bool) float64 {
	raw, ok := obj[key]
	if !ok || raw == nil {
		v.add(key + " is required")
		return 0
	}
	f, ok := parseFloat(raw)
	if !ok {
		v.add(key + " must be a number")
		return 0
	}
	if strictPositive && f <= min {
		v.add(fmt.Sprintf("%s must be greater than %v", key, min))
		return 0
	}
	if !strictPositive && f < min {
		v.add(fmt.Sprintf("%s must be at least %v", key, min))
		return 0
	}
	return f
}

// optNum parses an optional number (or numeric string). Absent, null, or "" returns nil.
func (v *validator) optNum(obj map[string]any, key string, min float64) *float64 {
	raw, ok := obj[key]
	if !ok || raw == nil {
		return nil
	}
	if s, isStr := raw.(string); isStr && strings.TrimSpace(s) == "" {
		return nil
	}
	f, ok := parseFloat(raw)
	if !ok {
		v.add(key + " must be a number")
		return nil
	}
	if f < min {
		v.add(fmt.Sprintf("%s must be at least %v", key, min))
		return nil
	}
	return &f
}

// reqInt requires an exact integer (or numeric string) >= min.
func (v *validator) reqInt(obj map[string]any, key string, min int64) int64 {
	raw, ok := obj[key]
	if !ok || raw == nil {
		v.add(key + " is required")
		return 0
	}
	n, ok := parseInt(raw)
	if !ok {
		v.add(key + " must be an integer")
		return 0
	}
	if n < min {
		v.add(fmt.Sprintf("%s must be at least %d", key, min))
		return 0
	}
	return n
}

// optInt parses an optional integer (or numeric string). Absent, null, or "" returns nil.
func (v *validator) optInt(obj map[string]any, key string) *int64 {
	raw, ok := obj[key]
	if !ok || raw == nil {
		return nil
	}
	if s, isStr := raw.(string); isStr && strings.TrimSpace(s) == "" {
		return nil
	}
	n, ok := parseInt(raw)
	if !ok {
		v.add(key + " must be an integer")
		return nil
	}
	return &n
}

// optBool parses an optional boolean, defaulting to false when absent or null.
func optBool(obj map[string]any, key string) bool {
	raw, ok := obj[key]
	if !ok || raw == nil {
		return false
	}
	switch val := raw.(type) {
	case bool:
		return val
	case string:
		return strings.EqualFold(strings.TrimSpace(val), "true") || val == "1"
	case json.Number:
		i, err := val.Int64()
		return err == nil && i != 0
	case float64:
		return val != 0
	default:
		return false
	}
}

// optStringArray extracts a string array from obj[key]. Anything that is not
// a JSON array produces an empty slice [].
func optStringArray(obj map[string]any, key string) []string {
	raw, ok := obj[key]
	if !ok || raw == nil {
		return []string{}
	}
	arr, ok := raw.([]any)
	if !ok {
		return []string{}
	}
	out := make([]string, 0, len(arr))
	for _, el := range arr {
		if s, ok := scalarToString(el); ok {
			out = append(out, s)
		}
	}
	return out
}

// checkText validates that all non-nil strings are valid UTF-8 with no NUL bytes,
// matching PostgreSQL's TEXT rules on both engines.
func checkText(vals ...any) error {
	for _, v := range vals {
		switch s := v.(type) {
		case string:
			if err := dialect.Text(s); err != nil {
				return err
			}
		case *string:
			if s != nil {
				if err := dialect.Text(*s); err != nil {
					return err
				}
			}
		case []string:
			if err := dialect.Text(s...); err != nil {
				return err
			}
		}
	}
	return nil
}

// ---- SQL null conversion helpers ----

func nullStrPtr(ns sql.NullString) *string {
	if !ns.Valid {
		return nil
	}
	s := ns.String
	return &s
}

func nullFloatPtr(nf sql.NullFloat64) *float64 {
	if !nf.Valid {
		return nil
	}
	f := nf.Float64
	return &f
}

func strPtrArg(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func floatPtrArg(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

func boolToInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// ---- JSON response envelopes ----

type validationEnvelope struct {
	Errors  []string `json:"errors"`
	Message string   `json:"message"`
	Success bool     `json:"success"`
}

type errorEnvelope struct {
	Message string `json:"message"`
	Success bool   `json:"success"`
}

type dialectTextEnvelope struct {
	Error string `json:"error"`
}

// errRollback wraps a non-2xx HTTP response produced by a handler so that
// BaseHost.Tx rolls back the transaction atomically while Dispatch still
// returns the handler's exact response envelope to the caller.
type errRollback struct {
	resp *goja.Response
}

func (e *errRollback) Error() string { return "rollback" }

func jsonResponse(status int, payload any) (*goja.Response, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return &goja.Response{Status: status, Body: b}, nil
}

func validationResp(errs ...string) (*goja.Response, error) {
	return jsonResponse(http.StatusBadRequest, validationEnvelope{
		Errors:  errs,
		Message: "Validation failed",
		Success: false,
	})
}

func notFoundResp(msg string) (*goja.Response, error) {
	return jsonResponse(http.StatusNotFound, errorEnvelope{
		Message: msg,
		Success: false,
	})
}

func conflictResp(msg string) (*goja.Response, error) {
	return jsonResponse(http.StatusConflict, errorEnvelope{
		Message: msg,
		Success: false,
	})
}

func dialectRefusedResp(err error) (*goja.Response, error) {
	return jsonResponse(http.StatusBadRequest, dialectTextEnvelope{
		Error: err.Error(),
	})
}

func isDialectTextErr(err error) bool {
	return errors.Is(err, dialect.ErrText)
}
