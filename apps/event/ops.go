// Copyright 2023-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// ops.go — pure, deterministic, zero-effect functional primitives over typed
// Fact[T] collections.
//
// Every operator here is side-effect free (zero global state, zero network or
// storage I/O, never mutates its inputs) so multi-stage analytics, attribution,
// evaluation, and anomaly pipelines compose predictably and test directly in
// memory.

package event

import (
	"cmp"
	"slices"
	"time"
)

// Windowed holds all facts falling within a half-open UTC tumbling window
// [Start, End).
type Windowed[T any] struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
	Facts []Fact[T] `json:"facts"`
}

// Map transforms every Fact[A] into a Fact[B] while preserving input order.
// Returns an empty non-nil slice when facts is empty.
func Map[A, B any](facts []Fact[A], fn func(Fact[A]) Fact[B]) []Fact[B] {
	out := make([]Fact[B], len(facts))
	for i, f := range facts {
		out[i] = fn(f)
	}
	return out
}

// Filter returns a new slice containing only the facts satisfying pred,
// preserving input order. Never mutates facts.
func Filter[T any](facts []Fact[T], pred func(Fact[T]) bool) []Fact[T] {
	out := make([]Fact[T], 0, len(facts))
	for _, f := range facts {
		if pred(f) {
			out = append(out, f)
		}
	}
	return out
}

// Fold reduces facts left-to-right from init using step and returns the final
// accumulator.
func Fold[T, Acc any](facts []Fact[T], init Acc, step func(Acc, Fact[T]) Acc) Acc {
	acc := init
	for _, f := range facts {
		acc = step(acc, f)
	}
	return acc
}

// Group partitions facts by keyFn into a map from key to ordered fact slices.
// Relative order within each group matches the input order.
func Group[T any, K comparable](facts []Fact[T], keyFn func(Fact[T]) K) map[K][]Fact[T] {
	out := make(map[K][]Fact[T])
	for _, f := range facts {
		k := keyFn(f)
		out[k] = append(out[k], f)
	}
	return out
}

// Window partitions facts into half-open UTC-aligned tumbling windows of
// duration size: [start, start+size), where start = f.OccurredAt.UTC().Truncate(size).
//
// Windows are returned sorted ascending by Start, and facts within each window
// are sorted deterministically by (OccurredAt, ID). Returns an empty slice when
// facts is empty or size <= 0. Never mutates facts.
func Window[T any](facts []Fact[T], size time.Duration) []Windowed[T] {
	if len(facts) == 0 || size <= 0 {
		return []Windowed[T]{}
	}
	buckets := make(map[int64][]Fact[T])
	keys := make([]int64, 0)
	for _, f := range facts {
		start := f.OccurredAt.UTC().Truncate(size)
		ns := start.UnixNano()
		if _, exists := buckets[ns]; !exists {
			keys = append(keys, ns)
		}
		buckets[ns] = append(buckets[ns], f)
	}
	slices.Sort(keys)

	out := make([]Windowed[T], 0, len(keys))
	for _, ns := range keys {
		start := time.Unix(0, ns).UTC()
		fs := buckets[ns]
		slices.SortStableFunc(fs, func(a, b Fact[T]) int {
			if c := a.OccurredAt.UTC().Compare(b.OccurredAt.UTC()); c != 0 {
				return c
			}
			return cmp.Compare(a.ID, b.ID)
		})
		out = append(out, Windowed[T]{
			Start: start,
			End:   start.Add(size),
			Facts: fs,
		})
	}
	return out
}

// Project maps each typed Fact[A] into an arbitrary output value B while
// preserving input order.
func Project[A, B any](facts []Fact[A], fn func(Fact[A]) B) []B {
	out := make([]B, len(facts))
	for i, f := range facts {
		out[i] = fn(f)
	}
	return out
}
