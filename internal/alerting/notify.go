// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package alerting

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/url"
	"strings"
	"time"

	"github.com/thebluefowl/ployd/internal/db"
)

// Channel kinds.
const (
	KindEmail   = "email"
	KindSlack   = "slack"
	KindWebhook = "webhook"
)

// SMTP is the mail server email channels send through (install-level: the
// operator of the install names it, not a user).
type SMTP struct {
	Addr     string // host:port; empty turns email channels off
	From     string
	Username string
	Password string
}

// Message is what a channel is told.
type Message struct {
	Status        string    `json:"status"` // firing or resolved
	AlertRuleID   string    `json:"alertRuleId"`
	Name          string    `json:"name"`
	Severity      string    `json:"severity"`
	Message       string    `json:"message"`
	TeamID        string    `json:"teamId"`
	ProjectID     string    `json:"projectId,omitempty"`
	EnvironmentID string    `json:"environmentId,omitempty"`
	Value         *float64  `json:"value,omitempty"`
	At            time.Time `json:"at"`
}

// Notifier sends messages to channels. HTTP must be a client built on the
// outbound guard (internal/egress): webhook and Slack URLs are what users
// typed.
type Notifier struct {
	HTTP *http.Client
	SMTP SMTP
}

// ValidateTarget checks a channel's target: a list of addresses (email) or
// an http(s) URL.
func ValidateTarget(kind, target string, smtpOn bool) error {
	switch kind {
	case KindEmail:
		if !smtpOn {
			return errors.New("this install has no mail server (PLOYD_SMTP_ADDR) for email channels")
		}
		addrs := strings.Split(target, ",")
		if len(addrs) > 10 {
			return errors.New("at most 10 addresses")
		}
		for _, a := range addrs {
			if p, err := mail.ParseAddress(strings.TrimSpace(a)); err != nil || p.Name != "" {
				return fmt.Errorf("%q is not an email address", strings.TrimSpace(a))
			}
		}
	case KindSlack, KindWebhook:
		u, err := url.Parse(target)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil || len(target) > 2000 {
			return errors.New("target must be an http(s) URL without credentials")
		}
	default:
		return fmt.Errorf("unknown channel kind %q", kind)
	}
	return nil
}

// Describe is what of a target may be shown: addresses are, a URL is only
// its host (the path usually is the secret).
func Describe(kind, target string) string {
	if kind == KindEmail {
		return target
	}
	if u, err := url.Parse(target); err == nil {
		return u.Host
	}
	return ""
}

// Send delivers m to c.
func (n *Notifier) Send(ctx context.Context, c db.NotificationChannel, m Message) error {
	switch c.Kind {
	case KindEmail:
		return n.email(c.Target, m)
	case KindSlack:
		return n.post(ctx, c.Target, map[string]string{"text": text(m)})
	case KindWebhook:
		return n.post(ctx, c.Target, m)
	}
	return fmt.Errorf("unknown channel kind %q", c.Kind)
}

func text(m Message) string {
	icon := "FIRING"
	if m.Status == "resolved" {
		icon = "RESOLVED"
	}
	return fmt.Sprintf("[%s] %s (%s): %s", icon, m.Name, m.Severity, m.Message)
}

func (n *Notifier) post(ctx context.Context, target string, body any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := n.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("answered %d", resp.StatusCode)
	}
	return nil
}

// ErrNoMailServer is what email returns on an install without SMTP.
var ErrNoMailServer = errors.New("no mail server configured")

// Slack posts text to a Slack incoming-webhook URL (workflow steps).
func (n *Notifier) Slack(ctx context.Context, url, msg string) error {
	return n.post(ctx, url, map[string]string{"text": msg})
}

// Mail sends a plain-text mail to a comma-separated list of addresses
// (workflow steps).
func (n *Notifier) Mail(target, subject, body string) error { return n.mail(target, subject, body) }

func (n *Notifier) email(target string, m Message) error { return n.mail(target, text(m), text(m)) }

func (n *Notifier) mail(target, subject, body string) error {
	if n.SMTP.Addr == "" {
		return ErrNoMailServer
	}
	var to []string
	for _, a := range strings.Split(target, ",") {
		to = append(to, strings.TrimSpace(a))
	}
	subject = strings.NewReplacer("\r", " ", "\n", " ").Replace(subject)
	msg := "From: " + n.SMTP.From + "\r\nTo: " + strings.Join(to, ", ") + "\r\nSubject: " + subject +
		"\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" + body + "\r\n"
	var auth smtp.Auth
	if n.SMTP.Username != "" {
		host, _, _ := strings.Cut(n.SMTP.Addr, ":")
		auth = smtp.PlainAuth("", n.SMTP.Username, n.SMTP.Password, host)
	}
	return smtp.SendMail(n.SMTP.Addr, auth, n.SMTP.From, to, []byte(msg))
}
