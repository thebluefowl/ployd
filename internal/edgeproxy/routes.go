// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/thebluefowl/ployd/internal/edge/v1"
)

// RoutesKey is where the route map is written in object storage
// (contracts/routes.schema.json).
const RoutesKey = "routes/current.json"

// RouteTable is one immutable version of the route map; it is swapped whole
// on every change, so readers never lock.
type RouteTable struct {
	Revision    uint64
	Routes      map[string]*pb.Route
	AccessKeys  []*pb.AccessKey
	Settings    *pb.EdgeSettings
	GeneratedAt *timestamppb.Timestamp
}

// NormalizeHost lowercases h and strips a port and trailing dots; a
// bracketed IPv6 literal is kept whole (without the brackets).
func NormalizeHost(h string) string {
	h = strings.TrimRight(strings.TrimSpace(h), ".")
	if rest, ok := strings.CutPrefix(h, "["); ok {
		h, _, _ = strings.Cut(rest, "]")
	} else if i := strings.LastIndexByte(h, ':'); i >= 0 {
		h = h[:i]
	}
	return asciiLower(h)
}

// asciiLower lowercases ASCII letters only (strings.ToLower would also fold
// Unicode and change byte lengths). It returns s itself when nothing changes.
func asciiLower(s string) string {
	for i := 0; i < len(s); i++ {
		if c := s[i]; 'A' <= c && c <= 'Z' {
			b := []byte(s)
			for j := i; j < len(b); j++ {
				if 'A' <= b[j] && b[j] <= 'Z' {
					b[j] += 'a' - 'A'
				}
			}
			return string(b)
		}
	}
	return s
}

// TableFromSnapshot indexes a snapshot by normalized hostname.
func TableFromSnapshot(s *pb.RouteSnapshot) *RouteTable {
	t := &RouteTable{
		Revision:    s.GetRevision(),
		Routes:      make(map[string]*pb.Route, len(s.GetRoutes())),
		AccessKeys:  s.GetAccessKeys(),
		Settings:    s.GetSettings(),
		GeneratedAt: s.GetGeneratedAt(),
	}
	if t.Settings == nil {
		t.Settings = &pb.EdgeSettings{}
	}
	for _, r := range s.GetRoutes() {
		t.Routes[NormalizeHost(r.GetHostname())] = r
	}
	return t
}

// ToSnapshot is the disk and wire form, routes sorted by hostname.
func (t *RouteTable) ToSnapshot() *pb.RouteSnapshot {
	routes := make([]*pb.Route, 0, len(t.Routes))
	for _, r := range t.Routes {
		routes = append(routes, r)
	}
	slices.SortFunc(routes, func(a, b *pb.Route) int { return strings.Compare(a.Hostname, b.Hostname) })
	return &pb.RouteSnapshot{
		Revision:    t.Revision,
		Routes:      routes,
		GeneratedAt: t.GeneratedAt,
		AccessKeys:  t.AccessKeys,
		Settings:    t.Settings,
	}
}

// WithUpdate returns a copy of t with u applied.
func (t *RouteTable) WithUpdate(u *pb.RouteUpdate) *RouteTable {
	n := *t
	n.Routes = make(map[string]*pb.Route, len(t.Routes)+1)
	for k, v := range t.Routes {
		n.Routes[k] = v
	}
	n.Revision = max(t.Revision, u.GetRevision())
	host := NormalizeHost(u.GetHostname())
	if r := u.GetRoute(); r != nil && !u.GetRemoved() {
		n.Routes[host] = r
	} else {
		delete(n.Routes, host)
	}
	return &n
}

// Get returns the route for a normalized hostname.
func (t *RouteTable) Get(host string) *pb.Route { return t.Routes[host] }

// ManifestKeys are a route's SPA manifest keys, current first, then up to
// three previous releases.
func ManifestKeys(r *pb.Route) []string {
	spa := r.GetSpa()
	if spa == nil {
		return nil
	}
	keys := []string{spa.ManifestKey}
	return append(keys, spa.PreviousManifestKeys[:min(3, len(spa.PreviousManifestKeys))]...)
}

// Routes is the live route map and where it came from.
type Routes struct {
	table   atomic.Pointer[RouteTable]
	persist chan *RouteTable // latest wins; nil until StartPersister
	metrics *Metrics

	mu      sync.Mutex
	changed chan struct{} // closed, and replaced, on every Install
}

// NewRoutes returns an empty, not-yet-ready route map.
func NewRoutes(m *Metrics) *Routes {
	r := &Routes{metrics: m, changed: make(chan struct{})}
	r.table.Store(&RouteTable{Routes: map[string]*pb.Route{}, Settings: &pb.EdgeSettings{}})
	return r
}

// Current is the route map in use.
func (r *Routes) Current() *RouteTable { return r.table.Load() }

// IsLoaded reports whether any route map has been installed.
func (r *Routes) IsLoaded() bool { return r.metrics.ready.Load() }

// Install makes t the route map and queues it for the disk copy.
func (r *Routes) Install(t *RouteTable) {
	r.metrics.routeRevision.Set(float64(t.Revision))
	r.metrics.routes.Set(float64(len(t.Routes)))
	r.metrics.routeUpdates.Inc()
	r.table.Store(t)
	r.metrics.ready.Store(true)
	r.mu.Lock()
	close(r.changed)
	r.changed = make(chan struct{})
	r.mu.Unlock()
	if r.persist != nil {
		select { // drop the queued map, if any: only the newest matters
		case <-r.persist:
		default:
		}
		select {
		case r.persist <- t:
		default:
		}
	}
}

// Changed returns a channel closed by the next Install (the wake proxy waits
// on it). Take it before reading Current, so no change slips between.
func (r *Routes) Changed() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.changed
}

// Update applies u to the current map.
func (r *Routes) Update(u *pb.RouteUpdate) { r.Install(r.Current().WithUpdate(u)) }

const diskFile = "routes.pb"

// StartPersister writes every installed map to <dir>/routes.pb, latest wins,
// until ctx ends (then it writes the one still queued, if any, and closes
// done). It must be called before the first Install it should see.
func (r *Routes) StartPersister(ctx context.Context, dir string) (done <-chan struct{}) {
	ch := make(chan *RouteTable, 1)
	r.persist = ch
	fin := make(chan struct{})
	save := func(t *RouteTable) {
		b, err := proto.Marshal(t.ToSnapshot())
		if err == nil {
			err = saveDisk(dir, b)
		}
		if err != nil {
			log.Printf("saving last-known-good route map: %v", err)
		}
	}
	go func() {
		defer close(fin)
		for {
			select {
			case t := <-ch:
				save(t)
			case <-ctx.Done():
				select {
				case t := <-ch:
					save(t)
				default:
				}
				return
			}
		}
	}()
	return fin
}

func saveDisk(dir string, b []byte) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	tmp := filepath.Join(dir, diskFile+".tmp")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) //nolint:gosec // our own state dir
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, diskFile))
}

// LoadDisk is the last-known-good map from local disk, nil when there is no
// readable one.
func LoadDisk(dir string) *pb.RouteSnapshot {
	b, err := os.ReadFile(filepath.Join(dir, diskFile)) //nolint:gosec // our own state dir
	if err != nil {
		return nil
	}
	var s pb.RouteSnapshot
	if err := proto.Unmarshal(b, &s); err != nil {
		log.Printf("ignoring unreadable %s: %v", diskFile, err)
		return nil
	}
	return &s
}

// ParseRoutesJSON parses routes/current.json, the protojson form of
// RouteSnapshot, exactly as strictly as the Rust edge does (see reader):
// int64 as a string or a number, enums by name or number, camelCase names,
// unknown fields ignored, a route with exactly one of spa and server.
func ParseRoutesJSON(b []byte) (*pb.RouteSnapshot, error) {
	r := newReader(b, "routes")
	var revision json.RawMessage
	readOpt(r, "revision", &revision)
	var generatedAt string
	readOpt(r, "generatedAt", &generatedAt)
	snap := &pb.RouteSnapshot{}
	var err error
	if snap.Revision, err = uintValue(revision); err != nil {
		return nil, fmt.Errorf("routes.revision: %w", err)
	}
	for i, raw := range r.list("routes", false) {
		route, err := parseRoute(r.element("routes", i, raw))
		if err != nil {
			return nil, err
		}
		snap.Routes = append(snap.Routes, route)
	}
	for i, raw := range r.list("accessKeys", false) {
		k := r.element("accessKeys", i, raw)
		key := &pb.AccessKey{}
		var pub, notAfter string
		read(k, "keyId", false, &key.KeyId)
		read(k, "publicKey", false, &pub)
		readOpt(k, "notAfter", &notAfter)
		if k.err() != nil {
			return nil, k.err()
		}
		if key.PublicKey, err = base64.StdEncoding.DecodeString(pub); err != nil {
			return nil, fmt.Errorf("access key: %w", err)
		}
		if notAfter != "" {
			if key.NotAfter, err = parseTimestamp(notAfter); err != nil {
				return nil, err
			}
		}
		snap.AccessKeys = append(snap.AccessKeys, key)
	}
	if generatedAt != "" {
		if snap.GeneratedAt, err = parseTimestamp(generatedAt); err != nil {
			return nil, err
		}
	}
	if s := r.object("settings", false, true); s != nil {
		snap.Settings = &pb.EdgeSettings{}
		read(s, "authUrl", false, &snap.Settings.AuthUrl)
		read(s, "wakeTimeoutSeconds", false, &snap.Settings.WakeTimeoutSeconds)
		read(s, "trafficReportSeconds", false, &snap.Settings.TrafficReportSeconds)
		if s.err() != nil {
			return nil, s.err()
		}
	}
	if r.err() != nil {
		return nil, r.err()
	}
	return snap, nil
}

func parseRoute(r *reader) (*pb.Route, error) {
	rt := &pb.Route{}
	var kind json.RawMessage
	read(r, "hostname", false, &rt.Hostname)
	read(r, "teamId", false, &rt.TeamId)
	read(r, "projectId", false, &rt.ProjectId)
	read(r, "environmentId", false, &rt.EnvironmentId)
	readOpt(r, "kind", &kind)
	read(r, "releaseId", false, &rt.ReleaseId)
	read(r, "rateLimitRps", false, &rt.RateLimitRps)
	spa, server := r.object("spa", false, true), r.object("server", false, true)
	if p := r.object("protection", false, true); p != nil {
		rt.Protection = &pb.Protection{}
		read(p, "enabled", false, &rt.Protection.Enabled)
		read(p, "teamId", false, &rt.Protection.TeamId)
		if p.err() != nil {
			return nil, p.err()
		}
	}
	if r.err() != nil {
		return nil, r.err()
	}
	var err error
	switch {
	case spa != nil && server == nil:
		s := &pb.SpaTarget{}
		read(spa, "manifestKey", false, &s.ManifestKey)
		read(spa, "previousManifestKeys", false, &s.PreviousManifestKeys)
		if spa.err() != nil {
			return nil, spa.err()
		}
		rt.Target = &pb.Route_Spa{Spa: s}
	case spa == nil && server != nil:
		s := &pb.ServerTarget{}
		var state json.RawMessage
		read(server, "serviceHost", false, &s.ServiceHost)
		read(server, "servicePort", false, &s.ServicePort)
		readOpt(server, "state", &state)
		read(server, "routeTimeoutSeconds", false, &s.RouteTimeoutSeconds)
		for i, raw := range server.list("staticMounts", false) {
			m := server.element("staticMounts", i, raw)
			mount := &pb.StaticMount{}
			read(m, "pathPrefix", false, &mount.PathPrefix)
			read(m, "manifestKey", false, &mount.ManifestKey)
			s.StaticMounts = append(s.StaticMounts, mount)
		}
		if server.err() != nil {
			return nil, server.err()
		}
		st, err := enumValue(state, func(n string) (int32, bool) { v, ok := pb.ServerState_value[n]; return v, ok })
		if err != nil {
			return nil, err
		}
		s.State = pb.ServerState(st)
		rt.Target = &pb.Route_Server{Server: s}
	default:
		return nil, fmt.Errorf("route %q needs exactly one of spa, server", rt.Hostname)
	}
	k, err := enumValue(kind, func(n string) (int32, bool) { v, ok := pb.EnvironmentKind_value[n]; return v, ok })
	if err != nil {
		return nil, err
	}
	rt.Kind = pb.EnvironmentKind(k)
	if r.err() != nil {
		return nil, r.err()
	}
	return rt, nil
}

// uintValue reads a uint64 sent as a JSON number or a string; null and
// missing are 0.
func uintValue(raw json.RawMessage) (uint64, error) {
	if len(raw) == 0 || isNull(raw) {
		return 0, nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		n, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("%q is not a uint64", s)
		}
		return n, nil
	}
	var n uint64
	if err := json.Unmarshal(raw, &n); err != nil {
		return 0, fmt.Errorf("%s is not a uint64", raw)
	}
	return n, nil
}

// enumValue reads an enum sent by name or as an integer; null and missing
// are 0.
func enumValue(raw json.RawMessage, byName func(string) (int32, bool)) (int32, error) {
	if len(raw) == 0 || isNull(raw) {
		return 0, nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		v, ok := byName(s)
		if !ok {
			return 0, fmt.Errorf("unknown enum value %q", s)
		}
		return v, nil
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err != nil {
		return 0, fmt.Errorf("bad enum %s", raw)
	}
	return int32(n), nil //nolint:gosec // an out-of-range number is the Rust edge's wrap too
}

func parseTimestamp(s string) (*timestamppb.Timestamp, error) {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return nil, fmt.Errorf("timestamp %q: %w", s, err)
	}
	return timestamppb.New(t), nil
}
