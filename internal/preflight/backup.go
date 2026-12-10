// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package preflight

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

// BarmanPluginName is the CNPG-I name of CloudNativePG's barman-cloud
// plugin; its Service carries it in the label cnpg.io/pluginName, which is
// how the CNPG operator finds it.
const BarmanPluginName = "barman-cloud.cloudnative-pg.io"

const (
	barmanObjectStoreCRD = "objectstores.barmancloud.cnpg.io"
	cnpgClusterCRD       = "clusters.postgresql.cnpg.io"
	pluginNameLabel      = "cnpg.io/pluginName"
)

// BackupPlugin checks that backups can run when backup.enabled is on (the
// default of the small and standard profiles): with postgres.mode cnpg the
// chart's Cluster archives WAL through the barman-cloud plugin, and a
// Cluster naming a plugin the operator cannot find never starts, so the
// install would hang with no database. It needs the ObjectStore CRD and
// the plugin's Service (it runs beside the CNPG operator). With the dev
// database backups do nothing, which is worth a warning; an external
// Postgres is backed up by its own tooling.
type BackupPlugin struct {
	// Enabled is backup.enabled.
	Enabled bool
	// Mode is postgres.mode: dev, cnpg or external.
	Mode string
	// CRDs reads CustomResourceDefinitions.
	CRDs dynamic.Interface
	// Kube lists Services (in every namespace).
	Kube kubernetes.Interface
}

func (*BackupPlugin) Name() string  { return "backup-plugin" }
func (*BackupPlugin) Title() string { return "Backup plugin" }

func (c *BackupPlugin) Run(ctx context.Context) Result {
	if !c.Enabled {
		return skip("backup.enabled is off: the control-plane Postgres is not backed up (docs/RESTORE.md)")
	}
	switch c.Mode {
	case "cnpg":
	case "external":
		return skip("postgres.mode external: back that database up with its own tooling (backup.* only fills PloydConfig)")
	default:
		return warn("backup.enabled is on but postgres.mode is " + c.Mode + ": nothing is backed up; use postgres.mode cnpg (docs/RESTORE.md)")
	}
	crds := c.CRDs.Resource(crdGVR)
	for _, want := range []struct{ name, why string }{
		{cnpgClusterCRD, "CloudNativePG is not installed (postgres.mode cnpg needs its operator, 1.26 or later)"},
		{barmanObjectStoreCRD, "CloudNativePG's barman-cloud plugin is not installed"},
	} {
		_, err := crds.Get(ctx, want.name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return fail(want.why+": backup.enabled needs it", installHint...)
		}
		if err != nil {
			return fail("reading CRD " + want.name + ": " + err.Error())
		}
	}
	svcs, err := c.Kube.CoreV1().Services("").List(ctx, metav1.ListOptions{LabelSelector: pluginNameLabel + "=" + BarmanPluginName})
	if err != nil {
		return fail("listing the barman-cloud plugin's Service: " + err.Error())
	}
	if len(svcs.Items) == 0 {
		return fail("the barman-cloud ObjectStore CRD is installed but the plugin is not running (no Service labelled "+
			pluginNameLabel+"="+BarmanPluginName+"); the Postgres Cluster would never start", installHint...)
	}
	s := svcs.Items[0]
	return pass(fmt.Sprintf("barman-cloud plugin found (service %s/%s)", s.Namespace, s.Name))
}

var installHint = []string{
	"install it: hack/install-prereqs.sh (plugin-barman-cloud v0.6.0 in cnpg-system, after cert-manager and CloudNativePG)",
	"or turn backups off: --set backup.enabled=false",
}
