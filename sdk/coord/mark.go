package coord

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"time"
)

// A mark is an id one process puts in a named set for a while, which every process
// of the deployment reads: what one pod saw that the pod acting on it must know.
// A mark lapses unless it is put again. It is signed with a key of its own, over
// the set's name and the time, so an entry nobody holding the deployment's master
// put there names nothing, a mark is no member of the live set nor of another
// set, and a mark lifted from the KV is replayed for its ttl at most. A KV that
// cannot be asked answers this process's own marks.

// seal signs r as a mark in set.
func (c *Coord) seal(set string, r Record) string {
	mac := hmac.New(sha256.New, c.marks)
	mac.Write([]byte(set + "\x00" + r.ID + "\x00" + r.Instance + "\x00" + strconv.FormatInt(r.At, 10)))
	return hex.EncodeToString(mac.Sum(nil))
}

// Skew is how far two pods' clocks may disagree: a mark another pod put may be
// stamped this far from this pod's clock.
func (c *Coord) Skew() time.Duration { return c.p.Skew }

// Mark puts id in the set named name for ttl, stamped now.
func (c *Coord) Mark(ctx context.Context, name, id string, ttl time.Duration) {
	set := c.Key("mark", name)
	r := Record{ID: id, Instance: c.instance, At: time.Now().UnixMilli()}
	r.Sig = c.seal(set, r)
	if _, err := c.b.Join(ctx, set, r, ttl, true); err != nil {
		c.log.warn("mark", "coord: the shared marks are not answering; marking in this process", "set", name, "err", err)
		_, _ = c.local.Join(ctx, set, r, ttl, true)
	}
}

// Marked is every id in the set named name that was marked within ttl of now,
// with when it was marked.
func (c *Coord) Marked(ctx context.Context, name string, ttl time.Duration) map[string]time.Time {
	set := c.Key("mark", name)
	rs, err := c.b.Members(ctx, set, ttl)
	if err != nil {
		c.log.warn("marked", "coord: the shared marks are not answering; reading this process's", "set", name, "err", err)
		rs, _ = c.local.Members(ctx, set, ttl)
	}
	now := time.Now()
	out := map[string]time.Time{}
	for _, r := range rs {
		at := time.UnixMilli(r.At)
		if !hmac.Equal([]byte(r.Sig), []byte(c.seal(set, r))) || now.Sub(at) >= ttl+c.p.Skew || at.Sub(now) > c.p.Skew {
			continue
		}
		if at.After(out[r.ID]) {
			out[r.ID] = at
		}
	}
	return out
}
