// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package plan

import (
	"fmt"
	"strings"
	"time"
)

// Deploy is ployd.toml's [deploy] table as resolved (WP-30). It is stored
// on the release (resolved config, ployd.schema.json shape: deploy.pre,
// deploy.pre_timeout), where ployd-operator reads it: the pre command runs
// once as a Job on the new release's image, with the environment's runtime
// env, before the rollout starts.
type Deploy struct {
	// Pre is the shell command (run with /bin/sh -c).
	Pre string `json:"pre"`
	// PreTimeout is a Go duration; empty means the operator's default
	// (10 min).
	PreTimeout string `json:"pre_timeout,omitempty"`
}

// MaxPreTimeout bounds deploy.pre_timeout.
const MaxPreTimeout = 6 * time.Hour

type tomlDeploy struct {
	Pre        string `toml:"pre"`
	PreTimeout string `toml:"pre_timeout"`
}

// resolveDeploy checks [deploy]; nil when it sets no pre command. A pre
// command needs an image to run on, so an SPA with one is an error rather
// than a silently skipped migration.
func resolveDeploy(t tomlDeploy, workload string) (*Deploy, error) {
	pre := strings.TrimSpace(t.Pre)
	if pre == "" {
		if t.PreTimeout != "" {
			return nil, fmt.Errorf("plan: [deploy] pre_timeout is set but pre is not")
		}
		return nil, nil
	}
	if workload != WorkloadNodeServer {
		return nil, fmt.Errorf("plan: [deploy] pre needs a server app (it runs on the release's image); %s releases have none", workload)
	}
	d := &Deploy{Pre: pre}
	if t.PreTimeout != "" {
		v, err := time.ParseDuration(t.PreTimeout)
		if err != nil || v <= 0 || v > MaxPreTimeout {
			return nil, fmt.Errorf("plan: [deploy] pre_timeout %q is not a duration between 1s and %s", t.PreTimeout, MaxPreTimeout)
		}
		d.PreTimeout = t.PreTimeout
	}
	return d, nil
}
