// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package plan

import (
	"encoding/json"
	"io/fs"
	"strings"
	"testing"
)

func TestJobsFromPloydToml(t *testing.T) {
	files := memFiles{
		"package.json": `{"dependencies":{"vite":"6"},"scripts":{"build":"vite build"}}`,
		"ployd.toml": `
[[jobs]]
name = "refresh"
schedule = "*/30 * * * *"
path = "/api/cron/refresh"

[[jobs]]
name = "weekly"
schedule = "30 1 * * 1"
timezone = "Asia/Singapore"
path = "/api/cron/weekly"
method = "POST"
timeout = "90s"
retries = 0
`,
	}
	p, err := Resolve(files, Project{})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Jobs) != 2 {
		t.Fatalf("jobs = %+v", p.Jobs)
	}
	r := p.Jobs[0]
	if r.Method != "GET" || r.Retries == nil || *r.Retries != 1 || r.Path != "/api/cron/refresh" {
		t.Errorf("defaults not filled: %+v", r)
	}
	w := p.Jobs[1]
	if w.Method != "POST" || *w.Retries != 0 || w.Timezone != "Asia/Singapore" || w.Timeout != "90s" {
		t.Errorf("weekly = %+v", w)
	}
	// The plan is the release's resolved config: jobs appear under "jobs".
	b, _ := json.Marshal(p)
	if !strings.Contains(string(b), `"jobs":[{"name":"refresh","schedule":"*/30 * * * *","path":"/api/cron/refresh","method":"GET","retries":1}`) {
		t.Errorf("plan JSON: %s", b)
	}
}

func TestJobsRejected(t *testing.T) {
	for name, toml := range map[string]string{
		"bad name":      "[[jobs]]\nname = \"Bad\"\npath = \"/x\"\n",
		"both":          "[[jobs]]\nname = \"a\"\npath = \"/x\"\ncommand = \"x\"\n",
		"neither":       "[[jobs]]\nname = \"a\"\n",
		"relative path": "[[jobs]]\nname = \"a\"\npath = \"x\"\n",
		"six fields":    "[[jobs]]\nname = \"a\"\npath = \"/x\"\nschedule = \"0 * * * * *\"\n",
		"zone":          "[[jobs]]\nname = \"a\"\npath = \"/x\"\ntimezone = \"Mars/Base\"\n",
		"method":        "[[jobs]]\nname = \"a\"\npath = \"/x\"\nmethod = \"PUT\"\n",
		"timeout":       "[[jobs]]\nname = \"a\"\npath = \"/x\"\ntimeout = \"soon\"\n",
		"retries":       "[[jobs]]\nname = \"a\"\npath = \"/x\"\nretries = 9\n",
		"twice":         "[[jobs]]\nname = \"a\"\npath = \"/x\"\n[[jobs]]\nname = \"a\"\npath = \"/y\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Resolve(memFiles{"index.html": "x", "ployd.toml": toml}, Project{})
			if err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

type memFiles map[string]string

func (m memFiles) Has(p string) bool { _, ok := m[p]; return ok }

func (m memFiles) Read(p string) ([]byte, error) {
	if v, ok := m[p]; ok {
		return []byte(v), nil
	}
	return nil, fs.ErrNotExist
}
