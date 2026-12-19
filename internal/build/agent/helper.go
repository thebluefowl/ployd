// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/thebluefowl/ployd/internal/build/logs"
	"github.com/thebluefowl/ployd/internal/build/source"
)

// An SPA build runs the repo's install and build commands, so the container
// that runs them must not hold the source token or the object storage keys.
// RunHelper is a second container of the pod that does, and does only two
// fixed things for the build container: fetch the source into the
// workspace, and upload the output directory. The build container asks
// with <step>.req files in the shared ctl volume and reads <step>.res
// (JSON, the step's redacted log and its error). Everything the helper acts
// on (URL, plan, release, bucket) comes from its own environment, never
// from the ctl volume or the repo.

// maxStepLog caps a step's log kept in its result.
const maxStepLog = 1 << 20

type stepResult struct {
	Log   string `json:"log"`
	Error string `json:"error,omitempty"`
}

// RunHelper serves the build container's requests until ctx ends.
func RunHelper(ctx context.Context, c Config) error {
	token := readSecret(c.SecretsDir, "source/token")
	s3Key := readSecret(c.SecretsDir, "s3/access-key-id")
	s3Secret := readSecret(c.SecretsDir, "s3/secret-access-key")
	red := logs.NewRedactor(token, s3Secret)
	steps := map[string]func(context.Context, io.Writer) error{
		"fetch": func(ctx context.Context, _ io.Writer) error {
			return fetchSource(ctx, c, &http.Client{Timeout: 10 * time.Minute}, token, filepath.Join(c.Workspace, "src"))
		},
		"upload": func(ctx context.Context, w io.Writer) error {
			out, err := outputDir(c)
			if err != nil {
				return err
			}
			return upload(ctx, c, w, out, c.Plan.Sync, s3Key, s3Secret)
		},
	}
	for {
		for _, name := range []string{"fetch", "upload"} {
			if _, err := os.Lstat(filepath.Join(c.CtlDir, name+".req")); err != nil {
				continue
			}
			if _, err := os.Lstat(filepath.Join(c.CtlDir, name+".res")); err == nil {
				continue
			}
			if err := serveStep(ctx, c, name, red, steps[name]); err != nil {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func serveStep(ctx context.Context, c Config, name string, red *logs.Redactor, fn func(context.Context, io.Writer) error) error {
	var buf bytes.Buffer
	w := &logs.Writer{W: &capWriter{w: &buf, left: maxStepLog}, R: red}
	err := fn(ctx, w)
	_ = w.Flush()
	if ctx.Err() != nil {
		return nil // shutting down: the request is answered by nobody
	}
	res := stepResult{Log: buf.String()}
	if err != nil {
		res.Error = red.RedactString(err.Error())
	}
	b, _ := json.Marshal(res)
	// Written aside and renamed in, so the build container never reads half
	// a result and a symlink it planted at the name is replaced, not followed.
	tmp := filepath.Join(c.CtlDir, name+".res.tmp")
	_ = os.Remove(tmp)
	f, err := os.OpenFile(filepath.Clean(tmp), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(c.CtlDir, name+".res"))
}

// capWriter keeps at most left bytes and swallows the rest.
type capWriter struct {
	w    io.Writer
	left int
}

func (c *capWriter) Write(p []byte) (int, error) {
	n := len(p)
	if len(p) > c.left {
		p = p[:c.left]
	}
	c.left -= len(p)
	_, err := c.w.Write(p)
	return n, err
}

// outputDir is the plan's output directory, resolved; it must stay inside
// the extracted source, so a symlink in the repo cannot point the upload at
// a file of this container.
func outputDir(c Config) (string, error) {
	if c.Plan == nil {
		return "", errors.New("the helper has no build plan")
	}
	src, err := filepath.EvalSymlinks(filepath.Join(c.Workspace, "src"))
	if err != nil {
		return "", err
	}
	out, err := filepath.EvalSymlinks(filepath.Join(c.Workspace, "src", c.Plan.Root, c.Plan.Output))
	if err != nil {
		return "", err
	}
	if rel, err := filepath.Rel(src, out); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("output directory %q leaves the source tree", filepath.Join(c.Plan.Root, c.Plan.Output))
	}
	return out, nil
}

// AskHelper asks the helper for a step and prints its log.
func AskHelper(ctx context.Context, c Config, w io.Writer, name string) error {
	if err := os.WriteFile(filepath.Join(c.CtlDir, name+".req"), nil, 0o600); err != nil {
		return err
	}
	for {
		b, err := os.ReadFile(filepath.Clean(filepath.Join(c.CtlDir, name+".res")))
		if err == nil {
			var res stepResult
			if err := json.Unmarshal(b, &res); err != nil {
				return fmt.Errorf("%s: unreadable result: %w", name, err)
			}
			_, _ = io.WriteString(w, res.Log)
			if res.Error != "" {
				return errors.New(res.Error)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// fetchSource downloads the tarball and extracts it under dir.
func fetchSource(ctx context.Context, c Config, hc *http.Client, token, dir string) error {
	body, err := source.FetchURL(ctx, hc, c.SourceURL, token)
	if err != nil {
		return err
	}
	err = source.Extract(body, dir)
	_ = body.Close()
	return err
}
