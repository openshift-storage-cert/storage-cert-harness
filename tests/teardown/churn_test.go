//go:build teardown_e2e

package teardown_test

import (
	"os"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

type observation struct {
	ref
	State string
}

type sample map[types.UID]observation

func (s sample) record(r ref, state string) {
	s[r.UID] = observation{r, state}
}

func (s sample) namespaceObjects(t *testing.T, d direct, ns ref) {
	t.Helper()
	for _, kind := range []string{"Pod", "PersistentVolumeClaim", "RoleBinding", "ServiceAccount", "ConfigMap", "Secret"} {
		items := must(d.resource(kind, ns.Name).List(t.Context(), metav1.ListOptions{}))
		for _, item := range items.Items {
			state := "present"
			if item.GetDeletionTimestamp() != nil {
				state = "terminating"
			}
			s.record(identity(&item), state)
		}
	}
}

func (s sample) attachments(t *testing.T, d direct, pv ref) {
	t.Helper()
	list := must(d.resource("VolumeAttachment", "").List(t.Context(), metav1.ListOptions{}))
	for _, va := range list.Items {
		v, _, _ := unstructured.NestedString(va.Object, "spec", "source", "persistentVolumeName")
		if v == pv.Name {
			s.record(identity(&va), "present")
		}
	}
}

func (s sample) refresh(t *testing.T, d direct) {
	t.Helper()
	for uid, v := range s {
		if d.gone(t.Context(), v.ref) {
			s.record(v.ref, "deleted")
			continue
		}
		o, err := d.get(t.Context(), v.ref)
		if err != nil || o.GetUID() != uid {
			if d.gone(t.Context(), v.ref) {
				s.record(v.ref, "deleted")
				continue
			}
			t.Fatalf("resource changed during observation: %s %v", uid, err)
		}
		state := "present"
		if o.GetDeletionTimestamp() != nil {
			state = "terminating"
		}
		s.record(v.ref, state)
	}
}

func (s sample) compare(t *testing.T, report string, finished bool) {
	t.Helper()
	seen := map[types.UID]bool{}
	for _, line := range strings.Split(report, "\n") {
		fields := strings.Split(line, "\t")
		if len(fields) < 5 {
			continue
		}
		uid := types.UID(fields[3])
		if seen[uid] {
			t.Errorf("duplicate UID %s", uid)
		}
		seen[uid] = true
		v, ok := s[uid]
		if !ok {
			t.Errorf("ledger UID outside independent sample: %s", line)
			continue
		}
		state := v.State
		if finished {
			state = "deleted"
		}
		if fields[0] != v.Kind || fields[1] != v.Namespace || fields[2] != v.Name || fields[4] != state {
			t.Errorf("ledger row %s, expected %v state %s", line, v.ref, state)
		}
	}
	for uid, v := range s {
		if !seen[uid] {
			t.Errorf("ledger omitted %s %s (%s)", v.Kind, v.Name, uid)
		}
	}
	if !strings.Contains(report, "gaps=0\n") {
		t.Error("unexpected inventory gap")
	}
}

func settle(t *testing.T, p *planRun, d direct, a attempt, ns ref, s sample) {
	t.Helper()
	check(d.remove(t.Context(), ns))
	b := p.next(t, "EX-002")
	for _, v := range s {
		if !d.gone(t.Context(), v.ref) {
			t.Errorf("remaining at entry to B: %+v", v.ref)
		}
	}
	s.compare(t, p.report(t, a, "finish", "deleted", nil), true)
	close(b.release)
	p.finish(t)
	p.report(t, b, "finish", "deleted", nil)
}

func checkpoint(t *testing.T, p *planRun, d direct, a attempt, ns ref, s sample) {
	t.Helper()
	s.namespaceObjects(t, d, ns)
	s.refresh(t, d)
	evidence(t, p, "api-before-teardown.json", s)
	close(a.release)
	s.compare(t, p.report(t, a, "before-teardown", "tracking", nil), false)
}

func mount(t *testing.T, d direct, ns, claim ref) ref {
	t.Helper()
	image := os.Getenv("CHAOS_POD_IMAGE")
	pod := identity(d.create(t.Context(), "Pod", ns.Name, "mount", "", map[string]any{
		"automountServiceAccountToken": false, "restartPolicy": "Never", "terminationGracePeriodSeconds": 1,
		"securityContext": map[string]any{"runAsNonRoot": true, "seccompProfile": map[string]any{"type": "RuntimeDefault"}},
		"containers": []any{map[string]any{"name": "mount", "image": image, "command": []any{"/bin/sh", "-c", "sleep 900"},
			"securityContext": map[string]any{"allowPrivilegeEscalation": false, "capabilities": map[string]any{"drop": []any{"ALL"}}},
			"volumeMounts":    []any{map[string]any{"name": "disk", "mountPath": "/data"}}}},
		"volumes": []any{map[string]any{"name": "disk", "persistentVolumeClaim": map[string]any{"claimName": claim.Name}}}}))
	until(t, "pod running with this PVC mounted", 4*time.Minute, func() bool {
		o := must(d.get(t.Context(), pod))
		phase, _, _ := unstructured.NestedString(o.Object, "status", "phase")
		return o.GetUID() == pod.UID && phase == "Running"
	})
	return pod
}

func TestReplacePodAndDeleteMountedClaim(t *testing.T) {
	d := newDirect(t)
	p := startPlan(t, "pod-replacement", kc, testNamespace())
	a := p.next(t, "EX-001")
	ns := d.ns(t, p.ns, a.id)
	claim, pv := d.disk(t, ns)
	s := sample{}
	s.record(ns, "present")
	s.record(pv, "present")
	old := mount(t, d, ns, claim)
	s.record(old, "present")
	s.attachments(t, d, pv)
	check(d.remove(t.Context(), old))
	until(t, "first pod UID deleted", 90*time.Second, func() bool { return d.gone(t.Context(), old) })
	replacement := mount(t, d, ns, claim)
	if replacement.Name != old.Name || replacement.UID == old.UID {
		t.Fatal("pod was not replaced")
	}
	s.attachments(t, d, pv)
	check(d.remove(t.Context(), claim))
	until(t, "mounted claim deletion timestamp", 45*time.Second, func() bool {
		o := must(d.get(t.Context(), claim))
		return o.GetUID() == claim.UID && o.GetDeletionTimestamp() != nil
	})
	t.Log("mid-run pod replacement", old.UID, "->", replacement.UID, "mounted PVC", claim.UID, "terminating")
	checkpoint(t, p, d, a, ns, s)
	if s[old.UID].State != "deleted" || s[replacement.UID].State != "present" || s[claim.UID].State != "terminating" {
		t.Fatal("unexpected independent sample")
	}
	start := time.Now()
	for time.Since(start) < 10*time.Second {
		if p.second.Load() || d.gone(t.Context(), claim) {
			t.Fatal("TR advanced or claim vanished while still mounted")
		}
		time.Sleep(time.Second)
	}
	check(d.remove(t.Context(), replacement))
	until(t, "PVC protection cleared after pod removal", 2*time.Minute, func() bool { return d.gone(t.Context(), claim) })
	settle(t, p, d, a, ns, s)
}

func TestReplaceBoundClaim(t *testing.T) {
	d := newDirect(t)
	p := startPlan(t, "pvc-replacement", kc, testNamespace())
	a := p.next(t, "EX-001")
	ns := d.ns(t, p.ns, a.id)
	firstClaim, firstPV := d.disk(t, ns)
	check(d.remove(t.Context(), firstClaim))
	until(t, "old claim UID absent", 90*time.Second, func() bool { return d.gone(t.Context(), firstClaim) })
	nextClaim, nextPV := d.disk(t, ns)
	if nextClaim.Name != firstClaim.Name || nextClaim.UID == firstClaim.UID || nextPV.UID == firstPV.UID {
		t.Fatal("claim or backing volume was not replaced")
	}
	until(t, "old PV reclaimed", 3*time.Minute, func() bool { return d.gone(t.Context(), firstPV) })
	t.Log("mid-run PVC replacement", firstClaim.UID, "->", nextClaim.UID, "PVs", firstPV.UID, "->", nextPV.UID)
	s := sample{}
	for _, r := range []ref{ns, firstClaim, firstPV, nextClaim, nextPV} {
		s.record(r, "present")
	}
	checkpoint(t, p, d, a, ns, s)
	for _, r := range []ref{firstClaim, firstPV} {
		if s[r.UID].State != "deleted" {
			t.Fatalf("old object present: %+v", r)
		}
	}
	for _, r := range []ref{nextClaim, nextPV} {
		if s[r.UID].State != "present" {
			t.Fatalf("replacement missing: %+v", r)
		}
	}
	settle(t, p, d, a, ns, s)
}
