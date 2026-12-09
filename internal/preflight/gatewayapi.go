// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package preflight

import (
	"context"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

var (
	crdGVR          = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}
	gatewayClassGVR = schema.GroupVersionResource{Group: "gateway.networking.k8s.io", Version: "v1", Resource: "gatewayclasses"}
)

// gatewayCRDs are the Gateway API kinds Ployd uses and the version each must
// serve: the operator renders Gateways and HTTPRoutes, and ReferenceGrants for
// routes to ployd-edge in ployd-system.
var gatewayCRDs = []struct{ name, version string }{
	{"gatewayclasses.gateway.networking.k8s.io", "v1"},
	{"gateways.gateway.networking.k8s.io", "v1"},
	{"httproutes.gateway.networking.k8s.io", "v1"},
	{"referencegrants.gateway.networking.k8s.io", "v1beta1"},
}

// listenerSetCRDs: custom-domain certificates attach through ListenerSets
// (experimental XListenerSet until it graduates). Not used yet, so a
// missing one only warns.
var listenerSetCRDs = []string{
	"listenersets.gateway.networking.k8s.io",
	"xlistenersets.gateway.networking.x-k8s.io",
}

// bundleVersionAnnotation is set by the Gateway API project on every CRD.
const bundleVersionAnnotation = "gateway.networking.k8s.io/bundle-version"

// GatewayAPI checks the Gateway API CRDs, their bundle version and the
// GatewayClass the shared Gateway uses.
type GatewayAPI struct {
	Client dynamic.Interface
	// MinVersion of the Gateway API bundle, e.g. "v1.2.0".
	MinVersion string
	// ClassName is the GatewayClass of the shared Gateway (gateway.className).
	ClassName string
}

func (*GatewayAPI) Name() string  { return "gateway-api" }
func (*GatewayAPI) Title() string { return "Gateway API" }

func (c *GatewayAPI) Run(ctx context.Context) Result {
	minV, err := parseMinor(c.MinVersion)
	if err != nil {
		return fail(fmt.Sprintf("bad minimum Gateway API version %q: %v", c.MinVersion, err))
	}
	crds := c.Client.Resource(crdGVR)
	var missing, problems []string
	bundle := ""
	for _, want := range gatewayCRDs {
		crd, err := crds.Get(ctx, want.name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			missing = append(missing, want.name)
			continue
		}
		if err != nil {
			return fail("reading CRD " + want.name + ": " + err.Error())
		}
		if !servesVersion(crd, want.version) {
			problems = append(problems, fmt.Sprintf("%s does not serve %s", want.name, want.version))
		}
		v := crd.GetAnnotations()[bundleVersionAnnotation]
		if v == "" {
			problems = append(problems, want.name+" has no "+bundleVersionAnnotation+" annotation")
			continue
		}
		have, err := parseMinor(v)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: unreadable bundle version %q", want.name, v))
			continue
		}
		if cmpVersion(have, minV) < 0 {
			problems = append(problems, fmt.Sprintf("%s is at %s, older than %s", want.name, v, c.MinVersion))
		}
		if bundle == "" || cmpVersion(have, mustMinor(bundle)) < 0 {
			bundle = v
		}
	}
	if len(missing) > 0 {
		return fail("Gateway API CRDs are not installed (install Envoy Gateway, or the standard Gateway API CRDs "+c.MinVersion+" or later)", missing...)
	}
	if len(problems) > 0 {
		return fail("the Gateway API CRDs do not meet the minimum "+c.MinVersion, problems...)
	}
	var notes []string
	hasListenerSet := false
	for _, name := range listenerSetCRDs {
		if _, err := crds.Get(ctx, name, metav1.GetOptions{}); err == nil {
			hasListenerSet = true
		}
	}
	if c.ClassName != "" {
		gc, err := c.Client.Resource(gatewayClassGVR).Get(ctx, c.ClassName, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			notes = append(notes, fmt.Sprintf("GatewayClass %q does not exist yet (gateway.className); the shared Gateway stays unprogrammed until it does", c.ClassName))
		case err != nil:
			notes = append(notes, fmt.Sprintf("reading GatewayClass %q: %v", c.ClassName, err))
		case !conditionTrue(gc, "Accepted"):
			notes = append(notes, fmt.Sprintf("GatewayClass %q is not Accepted by its controller", c.ClassName))
		}
	}
	if !hasListenerSet {
		notes = append(notes, "no ListenerSet CRD: custom domains will need a Gateway API version with ListenerSet support")
	}
	msg := fmt.Sprintf("bundle %s (minimum %s)", bundle, c.MinVersion)
	if len(notes) > 0 {
		return warn(msg, notes...)
	}
	if c.ClassName == "" {
		return pass(msg + ", ListenerSet available")
	}
	return pass(msg+", ListenerSet available", "GatewayClass "+c.ClassName+" accepted")
}

func mustMinor(s string) [3]int {
	v, _ := parseMinor(s)
	return v
}

func servesVersion(crd *unstructured.Unstructured, version string) bool {
	versions, _, _ := unstructured.NestedSlice(crd.Object, "spec", "versions")
	for _, v := range versions {
		m, ok := v.(map[string]any)
		if !ok {
			continue
		}
		if m["name"] == version && m["served"] == true {
			return true
		}
	}
	return false
}

func conditionTrue(obj *unstructured.Unstructured, typ string) bool {
	conds, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	for _, c := range conds {
		m, ok := c.(map[string]any)
		if ok && m["type"] == typ {
			return strings.EqualFold(fmt.Sprint(m["status"]), "True")
		}
	}
	return false
}
