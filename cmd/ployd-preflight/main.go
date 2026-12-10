// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Command ployd-preflight checks that a cluster can run Ployd safely
// (WP-31). The chart runs it as a pre-install and pre-upgrade hook Job
// (preflight.enabled); a failed check fails the install. It prints each
// check to its log and stores the report in the ConfigMap ployd-preflight.
//
//	ployd-preflight [run] [flags]   run the checks (default)
//	ployd-preflight serve --addr :8080
//	ployd-preflight probe --addr IP:PORT --expect open|blocked --timeout 90s
//
// serve and probe are the two halves of the NetworkPolicy check, run in
// pods the check starts from this same image.
//
// Secrets come from the environment: PLOYD_DATABASE_URL (external
// Postgres), AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY (object store) and
// CLOUDFLARE_API_TOKEN, or --cloudflare-token-secret ns/name to read the
// key api-token of a Secret through the API.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/thebluefowl/ployd/internal/preflight"
	"github.com/thebluefowl/ployd/internal/version"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	args := os.Args[1:]
	cmd := "run"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	var code int
	switch cmd {
	case "run":
		code = run(ctx, args)
	case "serve":
		code = serve(ctx, args)
	case "probe":
		code = probe(ctx, args)
	case "version":
		fmt.Println(version.Version, version.Commit)
	default:
		fmt.Fprintf(os.Stderr, "ployd-preflight: unknown command %q (run, serve, probe)\n", cmd)
		code = 2
	}
	os.Exit(code)
}

func serve(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := fs.String("addr", ":8080", "listen address")
	_ = fs.Parse(args)
	if err := preflight.Serve(ctx, *addr); err != nil {
		fmt.Fprintln(os.Stderr, "serve:", err)
		return 1
	}
	return 0
}

func probe(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("probe", flag.ExitOnError)
	addr := fs.String("addr", "", "server address IP:PORT")
	expect := fs.String("expect", "open", "open or blocked")
	timeout := fs.Duration("timeout", 90*time.Second, "give up after")
	_ = fs.Parse(args)
	if *addr == "" || (*expect != "open" && *expect != "blocked") {
		fmt.Fprintln(os.Stderr, "probe: --addr and --expect open|blocked are required")
		return 2
	}
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	err := preflight.Probe(ctx, preflight.ProbeOptions{Addr: *addr, ExpectBlocked: *expect == "blocked", Log: os.Stdout})
	if err != nil {
		fmt.Println("result:", err)
		return preflight.ProbeUnexpected
	}
	fmt.Println("result: as expected (" + *expect + ")")
	return 0
}

type options struct {
	kubeconfig, namespace, configMap string
	strict                           bool
	skip                             string
	timeout                          time.Duration

	minKube string

	probeImage, probePullPolicy string
	probeTimeout                time.Duration
	release                     string

	storageClass string

	builderTaint, builderNVMeLabel string

	gatewayEnabled bool
	gatewayClass   string
	gatewayAPIMin  string

	acme                bool
	domains             string
	cloudflareAPI       string
	cloudflareSecretRef string

	s3Endpoint, s3Bucket, s3Region string
	bucketCreatedByChart           bool

	postgresMode string
	backup       bool
}

func run(ctx context.Context, args []string) int {
	var o options
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	fs.StringVar(&o.kubeconfig, "kubeconfig", "", "kubeconfig (default: in-cluster, then $KUBECONFIG)")
	fs.StringVar(&o.namespace, "namespace", os.Getenv("POD_NAMESPACE"), "namespace of the report ConfigMap (the release namespace)")
	fs.StringVar(&o.configMap, "report-configmap", preflight.ConfigMapName, "report ConfigMap name; empty: do not store")
	fs.BoolVar(&o.strict, "strict", false, "warnings fail the preflight too")
	fs.StringVar(&o.skip, "skip", "", "comma-separated checks not to run")
	fs.DurationVar(&o.timeout, "check-timeout", 4*time.Minute, "timeout of each check")
	fs.StringVar(&o.minKube, "min-kubernetes", "1.31", "oldest supported Kubernetes minor")
	fs.StringVar(&o.probeImage, "probe-image", "", "image of the NetworkPolicy probe pods (this image)")
	fs.StringVar(&o.probePullPolicy, "probe-pull-policy", "IfNotPresent", "pull policy of the probe pods")
	fs.DurationVar(&o.probeTimeout, "probe-timeout", 90*time.Second, "how long a probe pod tries")
	fs.StringVar(&o.release, "release", "", "Helm release name (labels the probe namespace)")
	fs.StringVar(&o.storageClass, "storage-class", "", "StorageClass the build cache names (must exist)")
	fs.StringVar(&o.builderTaint, "builder-taint", "ployd.dev/builder", "taint key of builder nodes")
	fs.StringVar(&o.builderNVMeLabel, "builder-nvme-label", "ployd.dev/local-nvme", "label (=true) of nodes with local NVMe")
	fs.BoolVar(&o.gatewayEnabled, "gateway", true, "check the Gateway API (gateway.enabled)")
	fs.StringVar(&o.gatewayClass, "gateway-class", "ployd", "GatewayClass of the shared Gateway")
	fs.StringVar(&o.gatewayAPIMin, "gateway-api-min", "v1.2.0", "oldest supported Gateway API bundle version")
	fs.BoolVar(&o.acme, "acme", false, "the issuer is ACME DNS-01 on Cloudflare (gateway.acme.enabled)")
	fs.StringVar(&o.domains, "domains", "", "comma-separated domains the wildcard covers (main, preview)")
	fs.StringVar(&o.cloudflareAPI, "cloudflare-api", preflight.DefaultCloudflareAPI, "Cloudflare API base URL")
	fs.StringVar(&o.cloudflareSecretRef, "cloudflare-token-secret", "", "namespace/name of a Secret with key api-token (else $CLOUDFLARE_API_TOKEN)")
	fs.StringVar(&o.s3Endpoint, "s3-endpoint", os.Getenv("PLOYD_S3_ENDPOINT"), "object store endpoint")
	fs.StringVar(&o.s3Bucket, "s3-bucket", envOr("PLOYD_S3_BUCKET", "ployd"), "bucket")
	fs.StringVar(&o.s3Region, "s3-region", envOr("PLOYD_S3_REGION", "us-east-1"), "region")
	fs.BoolVar(&o.bucketCreatedByChart, "bucket-created-by-chart", false, "a later hook creates the bucket (storage.createBucket)")
	fs.StringVar(&o.postgresMode, "postgres-mode", "dev", "dev, cnpg or external ($PLOYD_DATABASE_URL)")
	fs.BoolVar(&o.backup, "backup", false, "backups are on (backup.enabled): check the barman-cloud plugin")
	_ = fs.Parse(args)

	rc, err := restConfig(o.kubeconfig)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ployd-preflight: kubeconfig:", err)
		return 1
	}
	cs, err := kubernetes.NewForConfig(rc)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ployd-preflight:", err)
		return 1
	}
	dc, err := dynamic.NewForConfig(rc)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ployd-preflight:", err)
		return 1
	}

	fmt.Printf("Ployd preflight %s: checking that this cluster can run Ployd.\n", version.Version)
	rep := (&preflight.Runner{
		Checks:   checks(ctx, o, cs, dc),
		Skip:     splitList(o.skip),
		Strict:   o.strict,
		Timeout:  o.timeout,
		Progress: os.Stdout,
	}).Run(ctx)
	fmt.Println()
	fmt.Print(rep.Text())

	if o.configMap != "" && o.namespace != "" {
		if err := preflight.SaveReport(ctx, cs, o.namespace, o.configMap, rep); err != nil {
			fmt.Fprintln(os.Stderr, "ployd-preflight:", err)
		} else {
			fmt.Printf("Report stored in configmap %s/%s.\n", o.namespace, o.configMap)
		}
	}
	if !rep.OK() {
		return 1
	}
	return 0
}

func checks(ctx context.Context, o options, cs kubernetes.Interface, dc dynamic.Interface) []preflight.Check {
	token, tokenErr := os.Getenv("CLOUDFLARE_API_TOKEN"), error(nil)
	if o.acme && o.cloudflareSecretRef != "" {
		token, tokenErr = secretKey(ctx, cs, o.cloudflareSecretRef, "api-token")
	}
	var labels map[string]string
	if o.release != "" {
		labels = map[string]string{"app.kubernetes.io/instance": o.release}
	}
	gw := preflight.Check(&preflight.GatewayAPI{Client: dc, MinVersion: o.gatewayAPIMin, ClassName: o.gatewayClass})
	if !o.gatewayEnabled {
		gw = skipped{name: "gateway-api", title: "Gateway API", why: "gateway.enabled is off"}
	}
	return []preflight.Check{
		&preflight.KubeVersion{Client: cs, Min: o.minKube},
		&preflight.NetworkPolicy{Client: cs, Image: o.probeImage, PullPolicy: corev1.PullPolicy(o.probePullPolicy),
			ProbeTimeout: o.probeTimeout, Labels: labels},
		&preflight.StorageClass{Client: cs, Named: o.storageClass},
		&preflight.BuilderPool{Client: cs, TaintKey: o.builderTaint, NVMeLabel: o.builderNVMeLabel},
		gw,
		&preflight.CloudflareDNS01{Enabled: o.acme, Token: token, TokenErr: tokenErr, Domains: splitList(o.domains), APIURL: o.cloudflareAPI},
		&preflight.ObjectStore{Endpoint: o.s3Endpoint, Bucket: o.s3Bucket, Region: o.s3Region,
			AccessKeyID: os.Getenv("AWS_ACCESS_KEY_ID"), SecretKey: os.Getenv("AWS_SECRET_ACCESS_KEY"),
			BucketCreatedByChart: o.bucketCreatedByChart},
		&preflight.Postgres{External: o.postgresMode == "external", Mode: o.postgresMode, DSN: os.Getenv("PLOYD_DATABASE_URL")},
		&preflight.BackupPlugin{Enabled: o.backup, Mode: o.postgresMode, CRDs: dc, Kube: cs},
	}
}

// skipped is a check that does not apply to this install.
type skipped struct{ name, title, why string }

func (s skipped) Name() string  { return s.name }
func (s skipped) Title() string { return s.title }
func (s skipped) Run(context.Context) preflight.Result {
	return preflight.Result{Status: preflight.Skip, Message: s.why}
}

func secretKey(ctx context.Context, cs kubernetes.Interface, ref, key string) (string, error) {
	ns, name, ok := strings.Cut(ref, "/")
	if !ok || ns == "" || name == "" {
		return "", fmt.Errorf("--cloudflare-token-secret %q is not namespace/name", ref)
	}
	s, err := cs.CoreV1().Secrets(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	v, ok := s.Data[key]
	if !ok {
		return "", errors.New("secret " + ref + " has no key " + key)
	}
	return string(v), nil
}

func restConfig(kubeconfig string) (*rest.Config, error) {
	if kubeconfig == "" {
		if rc, err := rest.InClusterConfig(); err == nil {
			return rc, nil
		}
	}
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	if kubeconfig != "" {
		rules.ExplicitPath = kubeconfig
	}
	return clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{}).ClientConfig()
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
