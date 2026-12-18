// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package extdb

import (
	"context"
	"encoding/json"
	"io"
	"net/netip"
	"os"
	"strings"
	"time"

	"github.com/thebluefowl/ployd/internal/egress"
)

// The test pod's environment.
const (
	// EnvSpec holds the Spec as JSON.
	EnvSpec = "PLOYD_DBCHECK_SPEC"
	// EnvDenyCIDRs holds further refused ranges, comma-separated.
	EnvDenyCIDRs = "PLOYD_DBCHECK_DENY_CIDRS"
	// TerminationLog is where Kubernetes reads a container's termination
	// message.
	TerminationLog = "/dev/termination-log"
)

// RunCheck is the test pod's program (`ployd-operator dbcheck`): it reads
// the Spec from getenv, runs it through the outbound guard and writes the
// Result as JSON to out (the termination log) and to stdout. It always
// exits 0 after writing a result: an unreachable database is a result,
// not a failure of the pod.
func RunCheck(ctx context.Context, getenv func(string) string, out, stdout io.Writer, timeout time.Duration) int {
	var s Spec
	res := Result{Message: "the test pod got no valid spec"}
	if err := json.Unmarshal([]byte(getenv(EnvSpec)), &s); err == nil {
		policy := egress.Policy{}
		for _, c := range strings.Split(getenv(EnvDenyCIDRs), ",") {
			if p, err := netip.ParsePrefix(strings.TrimSpace(c)); err == nil {
				policy.DenyCIDRs = append(policy.DenyCIDRs, p)
			}
		}
		p := &Prober{Guard: egress.New(policy), Timeout: timeout}
		res = p.Probe(ctx, s)
	}
	b, _ := json.Marshal(res)
	_, _ = out.Write(b)
	_, _ = stdout.Write(append(b, '\n'))
	return 0
}

// Main runs RunCheck in a pod: the termination log, stdout, a 10 s timeout
// per address under an overall 50 s.
func Main() int {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second)
	defer cancel()
	f, err := os.OpenFile(TerminationLog, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return RunCheck(ctx, os.Getenv, io.Discard, os.Stdout, 10*time.Second)
	}
	defer func() { _ = f.Close() }()
	return RunCheck(ctx, os.Getenv, f, os.Stdout, 10*time.Second)
}
