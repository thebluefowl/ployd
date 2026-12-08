// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package db

import (
	"reflect"
	"strconv"
	"strings"
	"sync"
)

var colsCache sync.Map // reflect.Type -> string

// colsOf lists T's columns (its `db` tags, skipping "-") for SELECT and
// RETURNING, so a query always selects exactly what the struct scans.
func colsOf[T any]() string {
	t := reflect.TypeFor[T]()
	if v, ok := colsCache.Load(t); ok {
		return v.(string)
	}
	var cols []string
	for f := range t.Fields() {
		tag := f.Tag.Get("db")
		if tag == "" || tag == "-" || !f.IsExported() {
			continue
		}
		cols = append(cols, tag)
	}
	s := strings.Join(cols, ", ")
	colsCache.Store(t, s)
	return s
}

func itoa(i int) string { return strconv.Itoa(i) }
