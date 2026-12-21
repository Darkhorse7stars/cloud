// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package kv

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"fmt"
	"strconv"
	"sync"
	"time"

	"hanzo.ai/cloud/internal/driver/kv/zapclient"
	"hanzo.ai/cloud/sdk/coord"
)

const (
	zapKVMagic       = "ZAP\x00"
	zapKVVersion     = uint16(1)
	zapKVHeaderSize  = 16
	zapKVFieldPath   = 4
	zapKVFieldBody   = 12
	zapKVRespStatus  = 0
	zapKVRespBody    = 4
)

type (
	ZAPClient      = zapclient.ZAPClient
	ZAPOptions     = zapclient.ZAPOptions
	ZAPCmdReply    = zapclient.ZAPCmdReply
	ZAPServerError = zapclient.ZAPServerError
)

var ErrNotFound = zapclient.ErrNotFound

func IsZAPURL(raw string) bool                              { return zapclient.IsZAPURL(raw) }
func ParseZAPURL(rawURL string) (ZAPOptions, error)         { return zapclient.ParseZAPURL(rawURL) }
func OpenZAP(rawURL string) (*ZAPClient, error)             { return zapclient.OpenZAP(rawURL) }
func NewZAPClient(opts ZAPOptions) (*ZAPClient, error)      { return zapclient.NewZAPClient(opts) }

const envHanzoPQTLSDIR = zapclient.EnvHanzoPQTLSDIR

func readZAPKVFrame(r io.Reader) ([]byte, error)               { return zapclient.ReadZAPKVFrame(r) }
func encodeZAPKVRequest(path string, body []byte) []byte       { return zapclient.EncodeZAPKVRequest(path, body) }
func decodeZAPKVResponse(frame []byte) (uint32, []byte, error) { return zapclient.DecodeZAPKVResponse(frame) }

// ---------------------------------------------------------------------------
// coord.Backend over Pure-PQ mTLS 1.3 ZAP
// ---------------------------------------------------------------------------

// zapCoordBackend implements coord.Backend over ZAPClient with the same
// fail-fast circuit breaker discipline as the RESP kv backend.
type zapCoordBackend struct {
	c       *ZAPClient
	openFor time.Duration

	mu       sync.Mutex
	openTill time.Time
	probing  bool
}

var _ coord.Backend = (*zapCoordBackend)(nil)

func newZAPCoordBackend(rawURL string, openFor time.Duration) (*zapCoordBackend, error) {
	opts, err := ParseZAPURL(rawURL)
	if err != nil {
		return nil, fmt.Errorf("coord: KV_URL: %w", err)
	}
	opts.Timeout = callTimeout
	cli, err := NewZAPClient(opts)
	if err != nil {
		return nil, fmt.Errorf("coord: KV_URL: %w", err)
	}
	return &zapCoordBackend{c: cli, openFor: openFor}, nil
}

func (b *zapCoordBackend) ask(caller context.Context, q func(context.Context) error) error {
	b.mu.Lock()
	switch {
	case b.openTill.IsZero():
	case b.probing || time.Now().Before(b.openTill):
		b.mu.Unlock()
		return coord.ErrUnavailable
	default:
		b.probing = true
	}
	b.mu.Unlock()

	ctx, cancel := context.WithTimeout(caller, callTimeout)
	defer cancel()
	err := q(ctx)

	b.mu.Lock()
	defer b.mu.Unlock()
	b.probing = false
	if err != nil && caller.Err() != nil {
		return err
	}
	if err != nil && zapUnanswered(err) {
		b.openTill = time.Now().Add(b.openFor)
		return fmt.Errorf("%w: %v", coord.ErrUnavailable, err)
	}
	b.openTill = time.Time{}
	return err
}

func zapUnanswered(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	var srvErr *ZAPServerError
	if errors.As(err, &srvErr) {
		return false
	}
	return !errors.Is(err, ErrNotFound)
}

func (b *zapCoordBackend) Once(ctx context.Context, key string, ttl time.Duration) (bool, error) {
	var first bool
	err := b.ask(ctx, func(ctx context.Context) error {
		var err error
		first, err = b.c.SetNX(ctx, key, []byte("1"), ttl)
		return err
	})
	return first, err
}

func (b *zapCoordBackend) Counted(ctx context.Context, keys []string) ([]int, error) {
	var vals [][]byte
	err := b.ask(ctx, func(ctx context.Context) error {
		var err error
		vals, err = b.c.MGet(ctx, keys...)
		return err
	})
	if err != nil {
		return nil, err
	}
	used := make([]int, len(keys))
	for i, v := range vals {
		if len(v) > 0 {
			used[i], _ = strconv.Atoi(string(v))
		}
	}
	return used, nil
}

func (b *zapCoordBackend) Uncommit(ctx context.Context, key, id string, cents int64) error {
	return b.ask(ctx, func(ctx context.Context) error {
		_, err := b.c.Do(ctx, "ZREM", key, holdMember(id, cents))
		return err
	})
}

func (b *zapCoordBackend) Commit(ctx context.Context, key, id string, cents int64, ttl time.Duration) (int64, error) {
	var total int64
	err := b.ask(ctx, func(ctx context.Context) error {
		rep, err := b.c.Eval(ctx, commitScriptSrc, []string{key}, holdMember(id, cents), strconv.FormatInt(max(ttl.Milliseconds(), 1), 10))
		if err != nil {
			return err
		}
		total, err = rep.Int64()
		return err
	})
	return total, err
}

func (b *zapCoordBackend) Committed(ctx context.Context, key string) (int64, error) {
	var total int64
	err := b.ask(ctx, func(ctx context.Context) error {
		rep, err := b.c.Eval(ctx, committedScriptSrc, []string{key})
		if err != nil {
			return err
		}
		total, err = rep.Int64()
		return err
	})
	return total, err
}

func (b *zapCoordBackend) Take(ctx context.Context, key string, perMin int) (bool, error) {
	if perMin <= 0 {
		return true, nil
	}
	var n int64
	err := b.ask(ctx, func(ctx context.Context) error {
		rep, err := b.c.Eval(ctx, takeScriptSrc, []string{key}, strconv.FormatInt((time.Minute/time.Duration(perMin)).Milliseconds(), 10))
		if err != nil {
			return err
		}
		n, err = rep.Int64()
		return err
	})
	return n == 1, err
}

func (b *zapCoordBackend) Span(ctx context.Context, key string, now, length int64, open bool) (int64, error) {
	mode := ""
	if open {
		mode = "open"
	}
	keep := (time.Duration(length)*time.Second + coord.SpanKeep).Milliseconds()
	var start int64
	err := b.ask(ctx, func(ctx context.Context) error {
		rep, err := b.c.Eval(ctx, spanScriptSrc, []string{key},
			strconv.FormatInt(now, 10),
			strconv.FormatInt(length, 10),
			mode,
			strconv.FormatInt(keep, 10))
		if err != nil {
			return err
		}
		start, err = rep.Int64()
		return err
	})
	return start, err
}

func (b *zapCoordBackend) Join(ctx context.Context, set string, r coord.Record, ttl time.Duration, force bool) (*coord.Record, error) {
	mode := ""
	if force {
		mode = "force"
	}
	var rep ZAPCmdReply
	err := b.ask(ctx, func(ctx context.Context) error {
		var err error
		rep, err = b.c.Eval(ctx, joinScriptSrc, []string{set, set + ":addr", set + ":instance"},
			r.ID, r.Addr+"|"+strconv.FormatInt(r.At, 10)+"|"+r.Sig, r.Instance, strconv.FormatInt(ttl.Milliseconds(), 10), mode)
		return err
	})
	if err != nil {
		return nil, err
	}
	if parts, ok := rep.StringSlice(); ok && len(parts) == 3 {
		held := parseRecord(r.ID, parts[1], parts[2])
		return &held, nil
	}
	return nil, nil
}

func (b *zapCoordBackend) Leave(ctx context.Context, set, id, instance string) error {
	return b.ask(ctx, func(ctx context.Context) error {
		_, err := b.c.Eval(ctx, leaveScriptSrc, []string{set, set + ":addr", set + ":instance"}, id, instance)
		return err
	})
}

func (b *zapCoordBackend) Members(ctx context.Context, set string, ttl time.Duration) ([]coord.Record, error) {
	var rep ZAPCmdReply
	err := b.ask(ctx, func(ctx context.Context) error {
		var err error
		rep, err = b.c.Eval(ctx, membersScriptSrc, []string{set, set + ":addr", set + ":instance"}, strconv.FormatInt(ttl.Milliseconds(), 10))
		return err
	})
	if err != nil {
		return nil, err
	}
	flat, ok := rep.StringSlice()
	if !ok {
		return nil, nil
	}
	out := make([]coord.Record, 0, len(flat)/3)
	for i := 0; i+2 < len(flat); i += 3 {
		out = append(out, parseRecord(flat[i], flat[i+1], flat[i+2]))
	}
	return out, nil
}

func (b *zapCoordBackend) Spend(ctx context.Context, keys []string, scales []int, limit int, period time.Duration) (int, time.Time, error) {
	args := make([]string, 0, 2+len(scales))
	args = append(args, strconv.Itoa(limit), strconv.FormatInt(period.Milliseconds(), 10))
	for _, s := range scales {
		args = append(args, strconv.Itoa(s))
	}
	var rep ZAPCmdReply
	err := b.ask(ctx, func(ctx context.Context) error {
		var err error
		rep, err = b.c.Eval(ctx, spendScriptSrc, keys, args...)
		return err
	})
	if err != nil {
		return 0, time.Time{}, err
	}
	var res []int64
	if err := json.Unmarshal(rep.Raw, &res); err != nil || len(res) != 2 {
		return 0, time.Time{}, fmt.Errorf("coord: spend answered unexpected payload %s", string(rep.Raw))
	}
	return int(res[0]), time.UnixMilli(res[1]), nil
}

func (b *zapCoordBackend) Quota(ctx context.Context, keys []string, limits []int, ttls []time.Duration) ([]int, []time.Duration, bool, error) {
	args := make([]string, 0, 2*len(keys))
	for i := range keys {
		args = append(args, strconv.Itoa(limits[i]), strconv.FormatInt(max(ttls[i].Milliseconds(), 1), 10))
	}
	var rep ZAPCmdReply
	err := b.ask(ctx, func(ctx context.Context) error {
		var err error
		rep, err = b.c.Eval(ctx, quotaScriptSrc, keys, args...)
		return err
	})
	if err != nil {
		return nil, nil, false, err
	}
	var res []int64
	n := len(keys)
	if err := json.Unmarshal(rep.Raw, &res); err != nil || len(res) != 2*n+1 {
		return nil, nil, false, fmt.Errorf("coord: quota answered %d values for %d windows", len(res), n)
	}
	used, wait := make([]int, n), make([]time.Duration, n)
	for i := range keys {
		used[i] = int(res[i])
		wait[i] = time.Duration(res[n+i]) * time.Millisecond
	}
	return used, wait, res[2*n] == 1, nil
}

func (b *zapCoordBackend) Unquota(ctx context.Context, keys []string) error {
	return b.ask(ctx, func(ctx context.Context) error {
		_, err := b.c.Eval(ctx, unquotaScriptSrc, keys)
		return err
	})
}

func (b *zapCoordBackend) Publish(ctx context.Context, channel string, msg []byte) (int, error) {
	var n int64
	err := b.ask(ctx, func(ctx context.Context) error {
		rep, err := b.c.Do(ctx, "PUBLISH", channel, string(msg))
		if err != nil {
			return err
		}
		n, err = rep.Int64()
		return err
	})
	return int(n), err
}

func (b *zapCoordBackend) Close() {
	_ = b.c.Close()
}

func (b *zapCoordBackend) Exact() bool { return true }

// Lua script sources shared with kv.go.
const (
	joinScriptSrc = `
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
local dead = redis.call('ZRANGEBYSCORE', KEYS[1], '-inf', now)
for _, id in ipairs(dead) do
  redis.call('HDEL', KEYS[2], id)
  redis.call('HDEL', KEYS[3], id)
end
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', now)
if ARGV[5] ~= 'force' and redis.call('ZSCORE', KEYS[1], ARGV[1]) then
  local held = redis.call('HGET', KEYS[3], ARGV[1])
  if held and held ~= ARGV[3] then
    return {0, redis.call('HGET', KEYS[2], ARGV[1]) or '', held}
  end
end
redis.call('ZADD', KEYS[1], now + tonumber(ARGV[4]), ARGV[1])
redis.call('HSET', KEYS[2], ARGV[1], ARGV[2])
redis.call('HSET', KEYS[3], ARGV[1], ARGV[3])
return {1}
`
	membersScriptSrc = `#!lua flags=no-writes
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
local ids = redis.call('ZRANGEBYSCORE', KEYS[1], '(' .. now, now + tonumber(ARGV[1]))
local out = {}
for _, id in ipairs(ids) do
  local a = redis.call('HGET', KEYS[2], id)
  local i = redis.call('HGET', KEYS[3], id)
  if a and i then
    table.insert(out, id)
    table.insert(out, a)
    table.insert(out, i)
  end
end
return out
`
	leaveScriptSrc = `
if redis.call('HGET', KEYS[3], ARGV[1]) == ARGV[2] then
  redis.call('ZREM', KEYS[1], ARGV[1])
  redis.call('HDEL', KEYS[2], ARGV[1])
  redis.call('HDEL', KEYS[3], ARGV[1])
end
return 1
`
	spendScriptSrc = `
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
local limit = tonumber(ARGV[1])
local period = tonumber(ARGV[2])
local left = nil
local tight = 0
local reset = 0
for i, k in ipairs(KEYS) do
  local refused = (left ~= nil and left < 0)
  local n = tonumber(redis.call('GET', k) or '0')
  local ttl = redis.call('PTTL', k)
  local fresh = (ttl <= 0)
  if not (fresh and refused) then
    if fresh then
      n = 0
      ttl = period
    end
    local room = limit * tonumber(ARGV[2 + i]) - n
    local r = now + ttl
    if not refused then
      if fresh then
        redis.call('SET', k, 1, 'PX', period)
      else
        redis.call('INCR', k)
      end
      room = room - 1
      if left == nil or room < left then
        left = room
        tight = r
      end
    end
    if room <= 0 and r > reset then reset = r end
  end
end
if reset == 0 then reset = tight end
if left == nil then left = 9007199254740991 end
return {left, reset}
`
	takeScriptSrc = `
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
local interval = tonumber(ARGV[1])
local tat = tonumber(redis.call('GET', KEYS[1]) or '0')
if tat < now then tat = now end
local nxt = tat + interval
if nxt - now > 60000 then return 0 end
redis.call('SET', KEYS[1], nxt, 'PX', nxt - now)
return 1
`
	commitScriptSrc = `
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', now)
redis.call('ZADD', KEYS[1], now + tonumber(ARGV[2]), ARGV[1])
local last = redis.call('ZRANGE', KEYS[1], -1, -1, 'WITHSCORES')
redis.call('PEXPIRE', KEYS[1], math.max(tonumber(last[2]) - now, 1))
local sum = 0
for _, m in ipairs(redis.call('ZRANGE', KEYS[1], 0, -1)) do
  sum = sum + tonumber(string.match(m, ':(-?%d+)$'))
end
return sum
`
	committedScriptSrc = `#!lua flags=no-writes
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
local sum = 0
for _, m in ipairs(redis.call('ZRANGEBYSCORE', KEYS[1], '(' .. now, '+inf')) do
  sum = sum + tonumber(string.match(m, ':(-?%d+)$'))
end
return sum
`
	quotaScriptSrc = `
local n = #KEYS
local out = {}
local room = true
for i = 1, n do
  out[i] = tonumber(redis.call('GET', KEYS[i]) or '0')
  if out[i] >= tonumber(ARGV[2 * i - 1]) then room = false end
end
if room then
  for i = 1, n do
    out[i] = redis.call('INCR', KEYS[i])
    if redis.call('PTTL', KEYS[i]) < 0 then redis.call('PEXPIRE', KEYS[i], ARGV[2 * i]) end
  end
end
for i = 1, n do
  local ttl = redis.call('PTTL', KEYS[i])
  if ttl < 0 then ttl = tonumber(ARGV[2 * i]) end
  out[n + i] = ttl
end
out[2 * n + 1] = room and 1 or 0
return out
`
	unquotaScriptSrc = `
for i = 1, #KEYS do
  if tonumber(redis.call('GET', KEYS[i]) or '0') > 0 then redis.call('DECR', KEYS[i]) end
end
return 1
`
	spanScriptSrc = `
local s = tonumber(redis.call('GET', KEYS[1]) or '0')
local now = tonumber(ARGV[1])
if s > 0 and now < s + tonumber(ARGV[2]) then return s end
if ARGV[3] ~= 'open' then return 0 end
redis.call('SET', KEYS[1], now, 'PX', ARGV[4])
return now
`
)
