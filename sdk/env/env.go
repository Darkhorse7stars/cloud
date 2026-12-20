package env

import (
	"os"
	"strconv"
	"strings"
	"time"
)

// Or returns the variable named by key, or def when it is unset or blank.
//
// BLANK MEANS BLANK. A variable holding only spaces is not a value, and twenty-five
// packages disagreed about that — ten read it raw, so CLOUD_BRAND="   " named a
// brand of three spaces, and the blank travelled into a chain name and a model
// name before anything noticed. Trimming here is what makes "set" mean the same
// thing everywhere.
//
// The value is returned TRIMMED, since the padding was never part of it.
func Or(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

// First returns the first non-blank trimmed value among keys, or "" if none is set.
func First(keys ...string) string {
	for _, k := range keys {
		if v := Or(k, ""); v != "" {
			return v
		}
	}
	return ""
}

// Int returns the variable named by key as a positive integer, or def when it is
// unset, blank, unparseable, or not positive.
//
// A NON-POSITIVE VALUE TAKES THE DEFAULT, which is the whole reason this is one
// function. These bound something — a pool size, a page cap, a worker count — and
// a bound of zero is not a smaller bound, it is the absence of one. Eleven copies
// of this existed and two accepted any parseable int, so a typo could silently
// uncap what the variable was there to cap.
func Int(key string, def int) int {
	n, err := strconv.Atoi(Or(key, ""))
	if err != nil || n <= 0 {
		return def
	}
	return n
}

// Int64 returns the variable named by key as a positive int64, or def when it is
// unset, blank, unparseable, or not positive.
func Int64(key string, def int64) int64 {
	n, err := strconv.ParseInt(Or(key, ""), 10, 64)
	if err != nil || n <= 0 {
		return def
	}
	return n
}

// Float returns the variable named by key as a float64, or def when unset, blank,
// or unparseable.
func Float(key string, def float64) float64 {
	if v := Or(key, ""); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return def
}

// Bool returns the variable named by key parsed as a boolean ("1", "true", "yes",
// "on" => true; "0", "false", "no", "off" => false), or def when unset/blank/unrecognized.
func Bool(key string, def bool) bool {
	switch strings.ToLower(Or(key, "")) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return def
	}
}

// Duration returns the variable named by key parsed as a positive time.Duration,
// or def when unset, blank, unparseable, or not positive.
func Duration(key string, def time.Duration) time.Duration {
	if v := Or(key, ""); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return def
}

// List splits a comma-separated environment variable into trimmed non-empty items.
func List(key string) []string {
	raw := Or(key, "")
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// Cents returns the variable named by key as a non-negative minor-unit amount,
// and whether it was stated at all.
//
// The bool is the point: an amount has no sensible default, so a caller must be
// able to tell "not configured" from "configured as zero" — a free tier and an
// unpriced one are different answers. Unset, blank, unparseable or negative all
// answer (0, false).
func Cents(key string) (int64, bool) {
	n, err := strconv.ParseInt(Or(key, ""), 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}
