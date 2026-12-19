// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import "testing"

func TestTrafficReportsRequestsAndInFlight(t *testing.T) {
	var tr Traffic
	tr.Request("env_a")
	tr.Request("env_a")
	tr.Request("env_b")
	g1 := tr.Start("env_b")
	g2 := tr.Start("env_b")
	r := tr.Take()
	mustEq(t, "reports", len(r), 2)
	mustEq(t, "a requests", r[0].Requests, 2)
	mustEq(t, "a open", r[0].OpenConnections, 0)
	mustEq(t, "b requests", r[1].Requests, 1)
	mustEq(t, "b open", r[1].OpenConnections, 2)
	// env_a goes quiet: one zero report, then gone. env_b still has two in
	// flight.
	r = tr.Take()
	mustEq(t, "second reports", len(r), 2)
	mustEq(t, "a requests", r[0].Requests, 0)
	mustEq(t, "b open", r[1].OpenConnections, 2)
	g1()
	mustEq(t, "in flight", tr.InFlight("env_b"), 1)
	g2()
	// env_b's return to 0 is reported once.
	r = tr.Take()
	mustEq(t, "third reports", len(r), 1)
	mustEq(t, "b open", r[0].OpenConnections, 0)
	mustEq(t, "then nothing", len(tr.Take()), 0)
}
