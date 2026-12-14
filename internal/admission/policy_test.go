// Package admission tests the approver-identity ValidatingAdmissionPolicy
// shipped in config/admission against a real API server (envtest).
package admission

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	v1 "github.com/aayushsss1/tidewatch/api/v1alpha1"
)

const (
	ns    = "default"
	plain = "w-plain"

	incBob   = "inc@bob"
	incAlice = "inc@alice"
)

func assetsDir(t *testing.T) string {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") != "" {
		return ""
	}
	entries, _ := os.ReadDir(filepath.Join("..", "..", "bin", "k8s"))
	for _, e := range entries {
		if e.IsDir() {
			return filepath.Join("..", "..", "bin", "k8s", e.Name())
		}
	}
	t.Skip("no envtest assets: run `make test` or set KUBEBUILDER_ASSETS")
	return ""
}

func loadYAML(t *testing.T, name string, out any) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "config", "admission", name))
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.UnmarshalStrict(b, out); err != nil {
		t.Fatal(err)
	}
}

// as returns a client that acts as user (a cluster admin, so only admission can reject it).
func as(t *testing.T, cfg *rest.Config, s *runtime.Scheme, user string) client.Client {
	t.Helper()
	c := rest.CopyConfig(cfg)
	c.Impersonate = rest.ImpersonationConfig{UserName: user, Groups: []string{"system:masters"}}
	cl, err := client.New(c, client.Options{Scheme: s})
	if err != nil {
		t.Fatal(err)
	}
	return cl
}

func workload(name string, annos map[string]string) *v1.TideWorkload {
	return &v1.TideWorkload{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Annotations: annos},
		Spec: v1.TideWorkloadSpec{
			PolicyRef: v1.PolicyRef{Namespace: ns, Name: "p"},
			TargetRef: v1.TargetRef{APIVersion: "apps/v1", Kind: "Deployment", Name: name},
		},
	}
}

func TestApproverIdentityPolicy(t *testing.T) {
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
		BinaryAssetsDirectory: assetsDir(t),
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.Stop() })

	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := v1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := admissionv1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	admin := as(t, cfg, s, "admin")

	var pol admissionv1.ValidatingAdmissionPolicy
	var bind admissionv1.ValidatingAdmissionPolicyBinding
	loadYAML(t, "approver-identity-policy.yaml", &pol)
	loadYAML(t, "approver-identity-binding.yaml", &bind)
	if err := admin.Create(ctx, &pol); err != nil {
		t.Fatal(err)
	}
	if err := admin.Create(ctx, &bind); err != nil {
		t.Fatal(err)
	}

	alice, bob := as(t, cfg, s, "alice"), as(t, cfg, s, "bob")

	// The policy is compiled asynchronously: wait until it denies a forged approval.
	probe := workload("probe", map[string]string{v1.AnnoApprove: "inc@mallory"})
	deadline := time.Now().Add(30 * time.Second)
	for {
		err := alice.Create(ctx, probe)
		if apierrors.IsForbidden(err) {
			break
		}
		if err == nil {
			_ = alice.Delete(ctx, probe)
			probe = workload("probe", map[string]string{v1.AnnoApprove: "inc@mallory"})
		}
		if time.Now().After(deadline) {
			t.Fatalf("policy never became active (last error: %v)", err)
		}
		time.Sleep(500 * time.Millisecond)
	}

	mustForbid := func(name string, err error) {
		t.Helper()
		if !apierrors.IsForbidden(err) {
			t.Errorf("%s: want Forbidden, got %v", name, err)
		} else if !strings.Contains(err.Error(), "@alice") && !strings.Contains(err.Error(), "@bob") {
			t.Errorf("%s: message should name the expected username: %v", name, err)
		}
	}
	mustAllow := func(name string, err error) {
		t.Helper()
		if err != nil {
			t.Errorf("%s: want allowed, got %v", name, err)
		}
	}

	// CREATE.
	mustForbid("create with someone else's name", alice.Create(ctx, workload("w-forged", map[string]string{v1.AnnoApprove: incBob})))
	mustForbid("create without @", alice.Create(ctx, workload("w-nosep", map[string]string{v1.AnnoApprove: "inc"})))
	mustForbid("create with empty approver", alice.Create(ctx, workload("w-empty", map[string]string{v1.AnnoApprove: "inc@"})))
	mustForbid("create with extra @ (inc@bob@alice)", alice.Create(ctx, workload("w-multi", map[string]string{v1.AnnoApprove: "inc@bob@alice"})))
	mustForbid("create with spoofed suffix", alice.Create(ctx, workload("w-spoof", map[string]string{v1.AnnoApprove: "inc@alice (lead) @mallory"})))
	mustForbid("create with empty incident", alice.Create(ctx, workload("w-noinc", map[string]string{v1.AnnoApprove: "@alice"})))
	mustForbid("create reject as someone else", alice.Create(ctx, workload("w-rej", map[string]string{v1.AnnoReject: incBob})))
	mustForbid("create reject with extra @", alice.Create(ctx, workload("w-rej2", map[string]string{v1.AnnoReject: "inc@bob@alice"})))
	mustAllow("create reject as self", alice.Create(ctx, workload("w-rejown", map[string]string{v1.AnnoReject: incAlice})))
	mustAllow("create email username", as(t, cfg, s, "carol@example.com").Create(ctx, workload("w-email", map[string]string{v1.AnnoApprove: "inc@carol@example.com"})))
	mustAllow("create without annotation", alice.Create(ctx, workload(plain, nil)))
	mustAllow("create with own name", alice.Create(ctx, workload("w-own", map[string]string{v1.AnnoApprove: incAlice})))

	// UPDATE: adding or changing the annotation.
	w := &v1.TideWorkload{}
	if err := alice.Get(ctx, client.ObjectKey{Namespace: ns, Name: plain}, w); err != nil {
		t.Fatal(err)
	}
	w.Annotations = map[string]string{v1.AnnoApprove: incBob}
	mustForbid("update adds forged approval", alice.Update(ctx, w))
	w.Annotations = map[string]string{v1.AnnoApprove: incAlice}
	mustAllow("update adds own approval", alice.Update(ctx, w))

	// UPDATE by another user that leaves the annotation unchanged (the operator's other writes).
	w2 := &v1.TideWorkload{}
	if err := bob.Get(ctx, client.ObjectKey{Namespace: ns, Name: plain}, w2); err != nil {
		t.Fatal(err)
	}
	w2.Labels = map[string]string{"x": "y"}
	mustAllow("unrelated update with unchanged annotation", bob.Update(ctx, w2))

	// Changing someone else's pending approval is still checked.
	w2.Annotations = map[string]string{v1.AnnoApprove: "inc2@alice"}
	mustForbid("bob rewrites alice's approval", bob.Update(ctx, w2))

	// Removal, which is how the operator consumes the annotation.
	op := as(t, cfg, s, "system:serviceaccount:tidewatch-system:tidewatch-controller-manager")
	w3 := &v1.TideWorkload{}
	if err := op.Get(ctx, client.ObjectKey{Namespace: ns, Name: plain}, w3); err != nil {
		t.Fatal(err)
	}
	delete(w3.Annotations, v1.AnnoApprove)
	mustAllow("operator removes the annotation", op.Update(ctx, w3))
}
