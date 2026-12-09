// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package preflight

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// ConfigMapName is where the last report is kept (the admin area reads it).
const ConfigMapName = "ployd-preflight"

// Keys of the report ConfigMap.
const (
	KeyStatus = "status"
	KeyJSON   = "report.json"
	KeyText   = "report.txt"
)

// SaveReport writes the report to the ConfigMap name in namespace,
// creating or replacing it. It is not a Helm-managed object, so it
// survives a failed install for the admin to read.
func SaveReport(ctx context.Context, cs kubernetes.Interface, namespace, name string, rep *Report) error {
	js, err := rep.JSON()
	if err != nil {
		return err
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "ployd",
				"app.kubernetes.io/part-of":    "ployd",
				"app.kubernetes.io/component":  "preflight",
			},
		},
		Data: map[string]string{
			KeyStatus: string(rep.Status),
			KeyJSON:   string(js),
			KeyText:   rep.Text(),
		},
	}
	cms := cs.CoreV1().ConfigMaps(namespace)
	cur, err := cms.Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		_, err = cms.Create(ctx, cm, metav1.CreateOptions{})
	case err == nil:
		cur.Labels, cur.Data = cm.Labels, cm.Data
		_, err = cms.Update(ctx, cur, metav1.UpdateOptions{})
	}
	if err != nil {
		return fmt.Errorf("saving the report to configmap %s/%s: %w", namespace, name, err)
	}
	return nil
}
