// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import "container/list"

// lru is a least-recently-used map bounded by a weight (bytes for blobs, one
// per entry for manifests). It is not safe for concurrent use; Content
// guards each instance with a mutex.
type lru[V any] struct {
	capacity int
	weight   int
	order    *list.List // front is most recent
	items    map[string]*list.Element
}

type lruEntry[V any] struct {
	key    string
	val    V
	weight int
}

func newLRU[V any](capacity int) *lru[V] {
	return &lru[V]{capacity: capacity, order: list.New(), items: map[string]*list.Element{}}
}

func (l *lru[V]) get(k string) (v V, ok bool) {
	e, ok := l.items[k]
	if !ok {
		return v, false
	}
	l.order.MoveToFront(e)
	return e.Value.(*lruEntry[V]).val, true
}

// insert stores v with weight; an entry heavier than the whole capacity is
// not kept.
func (l *lru[V]) insert(k string, v V, weight int) {
	l.remove(k)
	if weight > l.capacity {
		return
	}
	l.items[k] = l.order.PushFront(&lruEntry[V]{k, v, weight})
	l.weight += weight
	for l.weight > l.capacity {
		oldest := l.order.Back()
		if oldest == nil {
			break
		}
		l.remove(oldest.Value.(*lruEntry[V]).key)
	}
}

func (l *lru[V]) remove(k string) {
	if e, ok := l.items[k]; ok {
		l.weight -= e.Value.(*lruEntry[V]).weight
		l.order.Remove(e)
		delete(l.items, k)
	}
}

func (l *lru[V]) len() int { return len(l.items) }
