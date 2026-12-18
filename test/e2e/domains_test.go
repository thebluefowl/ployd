// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build e2e

package e2e

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/thebluefowl/ployd/test/fixtures"
)

// WP-17 on kind (TestCustomDomains, CI job e2e-domains).
//
// A fake DNS server runs in the cluster: CoreDNS (the image kind already
// runs in kube-system, so nothing is pulled) serving the zone domains.test
// from a ConfigMap. ployd-api's check is pointed at it
// (PLOYD_DOMAINS_NAMESERVER) with a 5 s interval and the CNAME target
// gateway.domains.test. Certificates come from the kind dev CA
// (ClusterIssuer ployd-dev-ca, a CA issuer), not ACME HTTP-01: kind has no
// public DNS.
//
//   - 70 domains on five projects of the Vite fixture (an environment holds
//     at most 15: one HTTPRoute has 16 hostnames) are created before their
//     records exist (pending_dns), then the zone appears with a CNAME and
//     the project's TXT token for each: every one moves Pending → Verified
//     (pending_certificate) → Active and serves the fixture over TLS,
//     through 70 ListenerSets on the one Gateway (more than its own 64
//     listeners);
//   - notxt.domains.test has the CNAME but no TXT: it stays
//     pending_ownership and never gets a Certificate, a ListenerSet or a
//     place on a route;
//   - a hostname claimed by one project is refused for another
//     (hostname_taken); names under the main domain and reserved labels are
//     refused (hostname_reserved).

const (
	domainsZone     = "domains.test"
	domainsPerProj  = 14
	domainsProjects = 5
	fakeDNSName     = "ployd-fake-dns"
)

type apiDomain struct {
	ID       string `json:"id"`
	Hostname string `json:"hostname"`
	State    string `json:"state"`
	Message  string `json:"message"`
	DNS      struct {
		Target          string `json:"target"`
		OwnershipRecord string `json:"ownershipRecord"`
		OwnershipValue  string `json:"ownershipValue"`
	} `json:"dns"`
}

func TestCustomDomains(t *testing.T) {
	if os.Getenv("PLOYD_E2E_DOMAINS") == "" {
		t.Skip("PLOYD_E2E_DOMAINS=1 runs it (CI job e2e-domains): five builds and 70 certificates would not fit the main e2e job")
	}
	installChart(t)
	mainDomain := env("PLOYD_E2E_MAIN_DOMAIN", "ployd.test")
	// The CNAME target is in every domain's DNS instructions, read from
	// ployd-api's config when a domain is shown: set it before the first
	// domain is created (the chart's default is cname.<mainDomain>). The
	// fake DNS server comes later, once the ownership tokens are known.
	run(t, time.Minute, "kubectl", "-n", namespace, "set", "env", "deployment/"+release+"-api",
		"PLOYD_DOMAINS_TARGET=gateway."+domainsZone)
	waitAPIRolledOut(t)
	api := &apiClient{
		fw:    portForward(t, namespace, "svc/"+release+"-api", 80),
		token: env("PLOYD_E2E_BOOTSTRAP_TOKEN", "ployd-dev-bootstrap-token-e2e"),
		http:  &http.Client{Timeout: 30 * time.Second},
	}
	gh := portForward(t, namespace, "svc/ployd-fake-github", 80)
	t.Cleanup(func() {
		if t.Failed() {
			out, _ := runE(time.Minute, "kubectl", "get", "domains.ployd.dev,certificates,listenersets", "-A", "-o", "wide")
			dumpDiagnostics(t, "custom-domains", out)
		}
	})
	waitFor(t, 2*time.Minute, "the API", func() error {
		code, b, err := api.do(http.MethodGet, "/api/v1/me", nil, nil)
		if err != nil || code != http.StatusOK {
			return fmt.Errorf("%d %w %s", code, err, b)
		}
		return nil
	})
	var teams struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	api.must(t, http.StatusOK, http.MethodGet, "/api/v1/teams", nil, &teams)
	team := teams.Items[0].ID
	installation := fakeInstallation(t, gh, fixtureRepo)
	owner, name, _ := strings.Cut(fixtureRepo, "/")

	// Five projects of the Vite fixture, built by one push.
	var projects []project
	for i := range domainsProjects {
		slug := fmt.Sprintf("dom%d", i)
		var p project
		code, body, err := api.do(http.MethodPost, "/api/v1/teams/"+team+"/projects", map[string]any{
			"name": slug, "slug": slug,
			"repo": map[string]any{"owner": owner, "name": name, "installationId": installation},
		}, &p)
		switch {
		case err == nil && code == http.StatusCreated:
		case err == nil && code == http.StatusConflict:
			p = findProject(t, api, team, slug)
		default:
			t.Fatalf("create project %s: %d %v\n%s", slug, code, err, body)
		}
		projects = append(projects, p)
	}
	sha := fakePush(t, gh, map[string]any{"repo": fixtureRepo, "branch": "main"})
	for _, p := range projects {
		waitForBuild(t, api, p.ID, sha)
	}

	// The domains, before any DNS record exists.
	host := func(p, i int) string { return fmt.Sprintf("d%d-%d.%s", p, i, domainsZone) }
	create := func(p project, hostname string) (int, apiDomain, string) {
		var d apiDomain
		code, b, err := api.do(http.MethodPost, "/api/v1/projects/"+p.ID+"/domains", map[string]any{"hostname": hostname}, &d)
		if err != nil {
			t.Fatal(err)
		}
		return code, d, string(b)
	}
	tokens := map[string]string{} // hostname -> the project's token
	var all []apiDomain
	for pi, p := range projects {
		for i := range domainsPerProj {
			code, d, b := create(p, host(pi, i))
			if code == http.StatusConflict && strings.Contains(b, "hostname_taken") {
				d = findDomain(t, api, p.ID, host(pi, i)) // a re-run on the same cluster
			} else if code != http.StatusCreated {
				t.Fatalf("create %s: %d %s", host(pi, i), code, b)
			}
			if d.DNS.Target != "gateway."+domainsZone || d.DNS.OwnershipRecord != "_ployd-challenge."+d.Hostname {
				t.Fatalf("instructions: %+v", d)
			}
			tokens[d.Hostname] = d.DNS.OwnershipValue
			all = append(all, d)
		}
	}
	if code, d, b := create(projects[0], "notxt."+domainsZone); code != http.StatusCreated && !strings.Contains(b, "hostname_taken") {
		t.Fatalf("create notxt: %d %s", code, b)
	} else if code == http.StatusCreated && d.State != "pending_dns" {
		t.Fatalf("a new domain is %s", d.State)
	}
	// Acceptance: a hostname claimed by one project is refused for another.
	if code, _, b := create(projects[1], host(0, 0)); code != http.StatusConflict || !strings.Contains(b, "hostname_taken") {
		t.Fatalf("claimed by another project: %d %s", code, b)
	}
	// Acceptance: names under the main domain and reserved labels are refused.
	for _, h := range []string{"api." + mainDomain, "www." + mainDomain, "dom0." + mainDomain, mainDomain} {
		if code, _, b := create(projects[1], h); code != http.StatusConflict || !strings.Contains(b, "hostname_reserved") {
			t.Fatalf("%s: %d %s", h, code, b)
		}
	}

	// The fake DNS server and ployd-api pointed at it.
	startFakeDNS(t, tokens, "notxt."+domainsZone)
	run(t, time.Minute, "kubectl", "-n", namespace, "set", "env", "deployment/"+release+"-api",
		"PLOYD_DOMAINS_NAMESERVER="+fakeDNSName+"."+namespace+".svc.cluster.local:53", "PLOYD_DOMAINS_INTERVAL=5s")
	waitAPIRolledOut(t)
	api.fw.stop()
	api.fw = portForward(t, namespace, "svc/"+release+"-api", 80)

	// Acceptance: a domain moves Pending → Verified → Active.
	first := all[0]
	seen := []string{"pending_dns"}
	waitFor(t, 5*time.Minute, first.Hostname+" to become active", func() error {
		var d apiDomain
		code, b, err := api.do(http.MethodPost, "/api/v1/domains/"+first.ID+"/verify", nil, &d)
		if err != nil || code != http.StatusOK {
			return fmt.Errorf("verify: %d %w %s", code, err, b)
		}
		if seen[len(seen)-1] != d.State {
			seen = append(seen, d.State)
		}
		if d.State != "active" {
			return fmt.Errorf("%s (%s)", d.State, d.Message)
		}
		return nil
	})
	t.Logf("%s went %v", first.Hostname, seen)
	if !slices.Contains(seen, "active") || slices.Contains(seen, "error") {
		t.Fatalf("states %v", seen)
	}

	// Acceptance: more than 64 custom domains on one install all serve
	// over TLS.
	waitFor(t, 10*time.Minute, "all 70 domains to become active", func() error {
		pending := 0
		var some string
		for pi, p := range projects {
			var list struct {
				Items []apiDomain `json:"items"`
			}
			if code, b, err := api.do(http.MethodGet, "/api/v1/projects/"+p.ID+"/domains", nil, &list); err != nil || code != http.StatusOK {
				return fmt.Errorf("list: %d %w %s", code, err, b)
			}
			for _, d := range list.Items {
				if strings.HasPrefix(d.Hostname, fmt.Sprintf("d%d-", pi)) && d.State != "active" {
					pending++
					some = d.Hostname + "=" + d.State
				}
			}
		}
		if pending > 0 {
			return fmt.Errorf("%d not active yet (e.g. %s)", pending, some)
		}
		return nil
	})
	client := edgeClient(t)
	for pi := range projects {
		for i := range domainsPerProj {
			waitForPage(t, client, "https://"+host(pi, i)+"/", fixtures.ViteSPAText)
		}
	}
	lsCount := strings.Count(run(t, time.Minute, "kubectl", "get", "listenersets", "-A", "-l", "ployd.dev/domain",
		"-o", `jsonpath={range .items[*]}{.metadata.name}{"\n"}{end}`), "\n")
	if lsCount < domainsProjects*domainsPerProj {
		t.Fatalf("%d ListenerSets", lsCount)
	}

	// Acceptance: a domain without the TXT challenge never gets a
	// certificate or a route.
	var nd apiDomain
	for _, d := range listDomains(t, api, projects[0].ID) {
		if d.Hostname == "notxt."+domainsZone {
			nd = d
		}
	}
	if nd.State != "pending_ownership" {
		t.Fatalf("notxt: %+v", nd)
	}
	certs := run(t, time.Minute, "kubectl", "get", "certificates", "-A", "-o", `jsonpath={range .items[*]}{.spec.dnsNames}{"\n"}{end}`)
	routes := run(t, time.Minute, "kubectl", "get", "httproutes", "-A", "-o", `jsonpath={range .items[*]}{.spec.hostnames}{"\n"}{end}`)
	lss := run(t, time.Minute, "kubectl", "get", "listenersets", "-A", "-o", `jsonpath={range .items[*]}{.spec.listeners[*].hostname}{"\n"}{end}`)
	for what, out := range map[string]string{"Certificate": certs, "HTTPRoute": routes, "ListenerSet": lss} {
		if strings.Contains(out, "notxt."+domainsZone) {
			t.Fatalf("a %s names the domain without its TXT record:\n%s", what, out)
		}
	}
	resp, err := client.Get("https://notxt." + domainsZone + "/")
	if err == nil {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		resp.Body.Close()
		if strings.Contains(string(b), fixtures.ViteSPAText) {
			t.Fatalf("the domain without TXT serves the app: %d", resp.StatusCode)
		}
	}
}

func listDomains(t *testing.T, api *apiClient, projectID string) []apiDomain {
	t.Helper()
	var list struct {
		Items []apiDomain `json:"items"`
	}
	api.must(t, http.StatusOK, http.MethodGet, "/api/v1/projects/"+projectID+"/domains", nil, &list)
	return list.Items
}

func findDomain(t *testing.T, api *apiClient, projectID, hostname string) apiDomain {
	t.Helper()
	for _, d := range listDomains(t, api, projectID) {
		if d.Hostname == hostname {
			return d
		}
	}
	t.Fatalf("%s is taken but not by project %s", hostname, projectID)
	return apiDomain{}
}

// startFakeDNS runs CoreDNS in ployd-system with the zone domains.test: a
// gateway record, a CNAME to it and the TXT token for each hostname in
// tokens, and only the CNAME for each of noTXT.
func startFakeDNS(t *testing.T, tokens map[string]string, noTXT ...string) {
	t.Helper()
	image := strings.TrimSpace(run(t, time.Minute, "kubectl", "-n", "kube-system", "get", "deployment", "coredns",
		"-o", "jsonpath={.spec.template.spec.containers[0].image}"))
	var zone strings.Builder
	fmt.Fprintf(&zone, "$ORIGIN %s.\n@ 5 IN SOA ns.%s. admin.%s. %d 60 60 600 5\n@ 5 IN NS ns.%s.\nns 5 IN A 127.0.0.1\n",
		domainsZone, domainsZone, domainsZone, time.Now().Unix(), domainsZone)
	fmt.Fprintf(&zone, "gateway 5 IN A 192.0.2.1\n")
	label := func(h string) string { return strings.TrimSuffix(h, "."+domainsZone) }
	hosts := make([]string, 0, len(tokens))
	for h := range tokens {
		hosts = append(hosts, h)
	}
	slices.Sort(hosts)
	for _, h := range hosts {
		fmt.Fprintf(&zone, "%s 5 IN CNAME gateway.%s.\n_ployd-challenge.%s 5 IN TXT %q\n", label(h), domainsZone, label(h), tokens[h])
	}
	for _, h := range noTXT {
		fmt.Fprintf(&zone, "%s 5 IN CNAME gateway.%s.\n", label(h), domainsZone)
	}
	corefile := fmt.Sprintf("%s:1053 {\n  file /etc/coredns/zone.db\n  errors\n}\n.:1053 {\n  errors\n}\n", domainsZone)
	indent := func(s string) string { return "    " + strings.ReplaceAll(strings.TrimSuffix(s, "\n"), "\n", "\n    ") }
	manifest := fmt.Sprintf(`apiVersion: v1
kind: ConfigMap
metadata:
  name: %[1]s
  namespace: %[2]s
data:
  Corefile: |
%[3]s
  zone.db: |
%[4]s
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: %[1]s
  namespace: %[2]s
spec:
  replicas: 1
  selector:
    matchLabels: {app: %[1]s}
  template:
    metadata:
      labels: {app: %[1]s}
    spec:
      securityContext:
        runAsNonRoot: true
        runAsUser: 65532
        seccompProfile: {type: RuntimeDefault}
      containers:
        - name: coredns
          image: %[5]s
          imagePullPolicy: IfNotPresent
          args: ["-conf", "/etc/coredns/Corefile"]
          ports:
            - {containerPort: 1053, protocol: UDP}
            - {containerPort: 1053, protocol: TCP}
          # The CoreDNS image's binary carries the file capability
          # NET_BIND_SERVICE; with every capability dropped and no
          # privilege escalation the kernel refuses to exec it ("exec
          # /coredns: operation not permitted"), so keep that one, as
          # kube-system's CoreDNS does (restricted PSA allows it).
          securityContext:
            allowPrivilegeEscalation: false
            capabilities: {drop: [ALL], add: [NET_BIND_SERVICE]}
          readinessProbe:
            tcpSocket: {port: 1053}
            periodSeconds: 2
          volumeMounts:
            - {name: zone, mountPath: /etc/coredns}
      volumes:
        - name: zone
          configMap: {name: %[1]s}
---
apiVersion: v1
kind: Service
metadata:
  name: %[1]s
  namespace: %[2]s
spec:
  selector: {app: %[1]s}
  ports:
    - {name: dns, port: 53, targetPort: 1053, protocol: UDP}
    - {name: dns-tcp, port: 53, targetPort: 1053, protocol: TCP}
`, fakeDNSName, namespace, indent(corefile), indent(zone.String()), image)
	f := filepath.Join(t.TempDir(), "fake-dns.yaml")
	if err := os.WriteFile(f, []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	run(t, time.Minute, "kubectl", "apply", "-f", f)
	// A fresh pod reads the zone as written now (a ConfigMap update would
	// reach a running pod only after the kubelet's sync).
	run(t, time.Minute, "kubectl", "-n", namespace, "rollout", "restart", "deployment/"+fakeDNSName)
	run(t, 3*time.Minute, "kubectl", "-n", namespace, "rollout", "status", "deployment/"+fakeDNSName, "--timeout=2m")
}

// waitAPIRolledOut waits until ployd-api's rollout has finished and the
// replaced pods are gone. "rollout status" returns as soon as the new pod is
// ready, while the old one is still terminating: a port-forward opened then
// can land on the old pod, and the Service, which the fake GitHub posts
// webhooks to, may not list the new pod yet.
func waitAPIRolledOut(t *testing.T) {
	t.Helper()
	run(t, 4*time.Minute, "kubectl", "-n", namespace, "rollout", "status", "deployment/"+release+"-api", "--timeout=3m")
	waitFor(t, 2*time.Minute, "the replaced ployd-api pods to go", func() error {
		out, err := runE(30*time.Second, "kubectl", "-n", namespace, "get", "pods",
			"-l", "app.kubernetes.io/instance="+release+",app.kubernetes.io/component=api",
			"-o", `jsonpath={range .items[*]}{.metadata.name}{" "}{.metadata.deletionTimestamp}{"\n"}{end}`)
		if err != nil {
			return fmt.Errorf("%w: %s", err, out)
		}
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			if name, deleting, _ := strings.Cut(line, " "); strings.TrimSpace(deleting) != "" {
				return fmt.Errorf("%s is still terminating", name)
			}
		}
		return nil
	})
}
