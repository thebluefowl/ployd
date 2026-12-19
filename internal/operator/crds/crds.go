// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package crds applies Ployd's CustomResourceDefinitions at operator start
// (WP-33), by server-side apply with field manager ployd-operator. Helm
// installs charts/ployd/crds once and never updates them, so the operator
// does it on every upgrade.
//
// CRDs only move forward: a CRD whose stored versions include one the
// operator's copy does not serve is left alone and the operator refuses to
// start (that is a downgrade). Conversion webhooks are wired only for a CRD
// with more than one version (see docs/UPGRADING.md).
package crds

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"

	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

// FieldManager is the server-side apply field manager.
const FieldManager = "ployd-operator"

// Webhook is where the API server calls to convert between a CRD's
// versions. Needed only once a CRD has more than one version.
type Webhook struct {
	Namespace, Service string
	Port               int32
	CABundle           []byte
}

// Apply server-side applies every *.yaml in dir of fsys. c must know
// apiextensions v1 (see Scheme).
func Apply(ctx context.Context, c client.Client, fsys fs.FS, dir string, wh *Webhook) error {
	files, err := fs.Glob(fsys, path.Join(dir, "*.yaml"))
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return fmt.Errorf("no CRDs in %s", dir)
	}
	for _, f := range files {
		raw, err := fs.ReadFile(fsys, f)
		if err != nil {
			return err
		}
		var crd apiextv1.CustomResourceDefinition
		if err := yaml.UnmarshalStrict(raw, &crd); err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
		var cur apiextv1.CustomResourceDefinition
		switch err := c.Get(ctx, client.ObjectKey{Name: crd.Name}, &cur); {
		case apierrors.IsNotFound(err):
		case err != nil:
			return fmt.Errorf("get CRD %s: %w", crd.Name, err)
		default:
			if err := CheckForward(crd.Name, cur.Status.StoredVersions, &crd); err != nil {
				return err
			}
		}
		if err := setConversion(&crd, wh); err != nil {
			return err
		}
		obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&crd)
		if err != nil {
			return err
		}
		u := &unstructured.Unstructured{Object: obj}
		u.SetAPIVersion("apiextensions.k8s.io/v1")
		u.SetKind("CustomResourceDefinition")
		unstructured.RemoveNestedField(u.Object, "status")
		unstructured.RemoveNestedField(u.Object, "metadata", "creationTimestamp")
		if err := c.Apply(ctx, client.ApplyConfigurationFromUnstructured(u), client.FieldOwner(FieldManager), client.ForceOwnership); err != nil {
			return fmt.Errorf("apply CRD %s: %w", crd.Name, err)
		}
	}
	return nil
}

// CheckForward refuses a CRD whose stored versions include one want does
// not define: applying it would orphan objects stored in that version.
func CheckForward(name string, stored []string, want *apiextv1.CustomResourceDefinition) error {
	var known []string
	for _, v := range want.Spec.Versions {
		known = append(known, v.Name)
	}
	for _, s := range stored {
		if !slices.Contains(known, s) {
			return fmt.Errorf("CRD %s has objects stored as %s, which this release does not define (it knows %v): downgrades are not supported", name, s, known)
		}
	}
	return nil
}

func setConversion(crd *apiextv1.CustomResourceDefinition, wh *Webhook) error {
	if len(crd.Spec.Versions) < 2 {
		return nil
	}
	if wh == nil {
		return errors.New("CRD " + crd.Name + " has several versions and no conversion webhook is configured")
	}
	crd.Spec.Conversion = &apiextv1.CustomResourceConversion{
		Strategy: apiextv1.WebhookConverter,
		Webhook: &apiextv1.WebhookConversion{
			ConversionReviewVersions: []string{"v1"},
			ClientConfig: &apiextv1.WebhookClientConfig{
				CABundle: wh.CABundle,
				Service: &apiextv1.ServiceReference{
					Namespace: wh.Namespace, Name: wh.Service, Port: &wh.Port, Path: new("/convert"),
				},
			},
		},
	}
	return nil
}

// Scheme knows the apiextensions v1 types Apply reads.
func Scheme() *runtime.Scheme {
	s := runtime.NewScheme()
	_ = apiextv1.AddToScheme(s)
	return s
}
