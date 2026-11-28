package main

// golden-fixtures turns the objects of testdata/golden/stores.jsonl into
// fake-apiserver fixtures (testdata/fixtures/golden/objects.json): every
// store-test object becomes one object of a cluster, with a unique UID, so a
// whole-app scrape covers what the store tests cover.

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
)

// goTypes maps the store tests' Go types to apiVersion and kind.
var goTypes = map[string][2]string{
	"*v1.CertificateSigningRequest":        {"certificates.k8s.io/v1", "CertificateSigningRequest"},
	"*v1.ClusterRole":                      {"rbac.authorization.k8s.io/v1", "ClusterRole"},
	"*v1.ClusterRoleBinding":               {"rbac.authorization.k8s.io/v1", "ClusterRoleBinding"},
	"*v1.Role":                             {"rbac.authorization.k8s.io/v1", "Role"},
	"*v1.RoleBinding":                      {"rbac.authorization.k8s.io/v1", "RoleBinding"},
	"*v1.ConfigMap":                        {"v1", "ConfigMap"},
	"*v1.Endpoints":                        {"v1", "Endpoints"},
	"*v1.LimitRange":                       {"v1", "LimitRange"},
	"*v1.Namespace":                        {"v1", "Namespace"},
	"*v1.Node":                             {"v1", "Node"},
	"*v1.PersistentVolume":                 {"v1", "PersistentVolume"},
	"*v1.PersistentVolumeClaim":            {"v1", "PersistentVolumeClaim"},
	"*v1.Pod":                              {"v1", "Pod"},
	"*v1.ReplicationController":            {"v1", "ReplicationController"},
	"*v1.ResourceQuota":                    {"v1", "ResourceQuota"},
	"*v1.Secret":                           {"v1", "Secret"},
	"*v1.Service":                          {"v1", "Service"},
	"*v1.ServiceAccount":                   {"v1", "ServiceAccount"},
	"*v1.CronJob":                          {"batch/v1", "CronJob"},
	"*v1.Job":                              {"batch/v1", "Job"},
	"*v1.DaemonSet":                        {"apps/v1", "DaemonSet"},
	"*v1.Deployment":                       {"apps/v1", "Deployment"},
	"*v1.ReplicaSet":                       {"apps/v1", "ReplicaSet"},
	"*v1.StatefulSet":                      {"apps/v1", "StatefulSet"},
	"*v1.EndpointSlice":                    {"discovery.k8s.io/v1", "EndpointSlice"},
	"*v2.HorizontalPodAutoscaler":          {"autoscaling/v2", "HorizontalPodAutoscaler"},
	"*v1.Ingress":                          {"networking.k8s.io/v1", "Ingress"},
	"*v1.IngressClass":                     {"networking.k8s.io/v1", "IngressClass"},
	"*v1.NetworkPolicy":                    {"networking.k8s.io/v1", "NetworkPolicy"},
	"*v1.Lease":                            {"coordination.k8s.io/v1", "Lease"},
	"*v1.PodDisruptionBudget":              {"policy/v1", "PodDisruptionBudget"},
	"*v1.StorageClass":                     {"storage.k8s.io/v1", "StorageClass"},
	"*v1.VolumeAttachment":                 {"storage.k8s.io/v1", "VolumeAttachment"},
	"*v1.VolumeAttributesClass":            {"storage.k8s.io/v1", "VolumeAttributesClass"},
	"*v1.MutatingWebhookConfiguration":     {"admissionregistration.k8s.io/v1", "MutatingWebhookConfiguration"},
	"*v1.ValidatingWebhookConfiguration":   {"admissionregistration.k8s.io/v1", "ValidatingWebhookConfiguration"},
	"*v1.MutatingAdmissionPolicy":          {"admissionregistration.k8s.io/v1", "MutatingAdmissionPolicy"},
	"*v1.MutatingAdmissionPolicyBinding":   {"admissionregistration.k8s.io/v1", "MutatingAdmissionPolicyBinding"},
	"*v1.ValidatingAdmissionPolicy":        {"admissionregistration.k8s.io/v1", "ValidatingAdmissionPolicy"},
	"*v1.ValidatingAdmissionPolicyBinding": {"admissionregistration.k8s.io/v1", "ValidatingAdmissionPolicyBinding"},
}

// copyObj is a shallow copy (Python's dict(o)).
func copyObj(o *Obj) *Obj {
	c := newObj()
	for _, k := range o.Keys() {
		v, _ := o.Get(k)
		c.Set(k, v)
	}
	return c
}

func runGoldenFixtures() int {
	src := inRoot("testdata/golden/stores.jsonl")
	outDir := inRoot("testdata/fixtures/golden")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		fatal("%v", err)
	}
	f, err := os.Open(src)
	if err != nil {
		fatal("%v", err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 64<<20)
	var items []any
	seen, names := map[string]bool{}, map[[3]string]bool{}
	for n := 1; sc.Scan(); n++ {
		v, err := parsePy(sc.Text())
		if err != nil {
			fatal("%s:%d: %v", src, n, err)
		}
		rec := v.(*Obj)
		typ, _ := rec.Get("type")
		gt, ok := goTypes[typ.(string)]
		if !ok {
			fatal("%s:%d: unknown type %v", src, n, typ)
		}
		ov, _ := rec.Get("object")
		o := ov.(*Obj)
		key := dumpPy(o, "", true, true)
		if seen[key] {
			continue
		}
		seen[key] = true
		o = copyObj(o)
		o.Set("apiVersion", gt[0])
		o.Set("kind", gt[1])
		md := newObj()
		if m, ok := o.Get("metadata"); ok && truthy(m) {
			md = copyObj(m.(*Obj))
		}
		if _, ok := md.Get("name"); !ok {
			md.Set("name", fmt.Sprintf("golden-%d", n))
		}
		str := func(k string) string {
			if v, ok := md.Get(k); ok {
				return v.(string)
			}
			return ""
		}
		// Names are unique per kind and namespace in a real cluster
		// (client-go keys its WatchList buffer by namespace/name).
		if names[[3]string{gt[1], str("namespace"), str("name")}] {
			md.Set("name", fmt.Sprintf("%s-g%d", str("name"), n))
		}
		names[[3]string{gt[1], str("namespace"), str("name")}] = true
		md.Set("uid", fmt.Sprintf("golden-%04d-%s", n, str("uid")))
		o.Set("metadata", md)
		items = append(items, o)
	}
	if err := sc.Err(); err != nil {
		fatal("%v", err)
	}
	list := newObj("apiVersion", "v1", "kind", "List", "items", items)
	if err := os.WriteFile(filepath.Join(outDir, "objects.json"), []byte(dumpPy(list, " ", true, false)), 0o644); err != nil {
		fatal("%v", err)
	}
	fmt.Printf("%d objects\n", len(items))
	return 0
}
