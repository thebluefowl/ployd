// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package runtimelogs

import (
	"bufio"
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes"
)

// Kube reads logs from the Kubernetes API (observability off): no history
// beyond what the pods' logs still hold, found by the environment's labels.
type Kube struct {
	Client kubernetes.Interface
	// Poll is how often a tail looks for new pods (default 2 s).
	Poll time.Duration
}

type target struct{ pod, container string }

// targets lists the containers of the scope's pods that can have logs.
func (k *Kube) targets(ctx context.Context, s Scope) ([]target, error) {
	pods, err := k.Client.CoreV1().Pods(s.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: labels.SelectorFromSet(s.labels()).String()})
	if err != nil {
		return nil, err
	}
	var out []target
	for _, p := range pods.Items {
		if p.Status.Phase == corev1.PodPending {
			continue
		}
		for _, c := range p.Spec.Containers {
			out = append(out, target{p.Name, c.Name})
		}
	}
	return out, nil
}

// parse splits a line read with Timestamps: "<RFC3339Nano> text".
func parse(raw, pod string) (Line, bool) {
	ts, text, ok := strings.Cut(raw, " ")
	at, err := time.Parse(time.RFC3339Nano, ts)
	if !ok || err != nil {
		return Line{}, false
	}
	return Line{At: at.UTC(), Pod: pod, Text: text}, true
}

// Query implements Source: the last Limit lines of each container,
// filtered, merged and cut to Limit. shortcut: no paging beyond that
// (more is always false), since pod logs are a short window anyway.
func (k *Kube) Query(ctx context.Context, s Scope, p Params) ([]Line, bool, error) {
	ts, err := k.targets(ctx, s)
	if err != nil {
		return nil, false, err
	}
	var out []Line
	for _, t := range ts {
		rc, err := k.Client.CoreV1().Pods(s.Namespace).GetLogs(t.pod, &corev1.PodLogOptions{
			Container: t.container, Timestamps: true, TailLines: new(int64(p.Limit))}).Stream(ctx)
		if err != nil {
			continue // a pod that just ended or has no log yet
		}
		sc := bufio.NewScanner(rc)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			l, ok := parse(sc.Text(), t.pod)
			if ok && !l.At.Before(p.Start) && l.At.Before(p.End) && strings.Contains(l.Text, p.Contains) {
				out = append(out, l)
			}
		}
		_ = rc.Close()
	}
	sort.SliceStable(out, func(i, j int) bool {
		if p.Forward {
			return out[i].At.Before(out[j].At)
		}
		return out[i].At.After(out[j].At)
	})
	if len(out) > p.Limit {
		out = out[:p.Limit]
	}
	return out, false, nil
}

// Tail implements Source: it follows every container of the scope's pods,
// looking for new pods every Poll, until ctx ends.
func (k *Kube) Tail(ctx context.Context, s Scope, since time.Time, contains string, emit func(Line) error) error {
	poll := k.Poll
	if poll <= 0 {
		poll = 2 * time.Second
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	lines := make(chan Line)
	var wg sync.WaitGroup
	defer wg.Wait()
	following := map[target]bool{}
	follow := func(t target, from time.Time) {
		defer wg.Done()
		rc, err := k.Client.CoreV1().Pods(s.Namespace).GetLogs(t.pod, &corev1.PodLogOptions{
			Container: t.container, Timestamps: true, Follow: true,
			SinceTime: &metav1.Time{Time: from}}).Stream(ctx)
		if err != nil {
			return
		}
		defer func() { _ = rc.Close() }()
		sc := bufio.NewScanner(rc)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			l, ok := parse(sc.Text(), t.pod)
			if !ok || !strings.Contains(l.Text, contains) || l.At.Before(from) {
				continue
			}
			select {
			case lines <- l:
			case <-ctx.Done():
				return
			}
		}
	}
	tick := time.NewTicker(poll)
	defer tick.Stop()
	for {
		ts, err := k.targets(ctx, s)
		if err != nil && ctx.Err() == nil {
			return err
		}
		for _, t := range ts {
			if !following[t] {
				following[t] = true
				wg.Add(1)
				// shortcut: a container followed once is never re-followed, so a
				// restarted container's new log is missed until the stream is reopened.
				go follow(t, since)
			}
		}
		for waiting := true; waiting; {
			select {
			case <-ctx.Done():
				return nil
			case l := <-lines:
				if err := emit(l); err != nil {
					return err
				}
			case <-tick.C:
				waiting = false
			}
		}
	}
}
