package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

func testKube(t *testing.T, dir string) Kubernetes {
	t.Helper()
	k := Kubernetes{Enabled: true, Read: true, Write: true, Logs: true, Context: "test", Kubeconfig: filepath.Join(dir, "bot.yaml"), Mode: "flux", Repos: []string{"me/homelab"}, Namespaces: []string{"media", "monitoring"}, Deployments: []string{"media/fileshare"}}
	if err := os.WriteFile(k.Kubeconfig, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	return k
}

func TestKubernetesPolicy(t *testing.T) {
	k := testKube(t, t.TempDir())
	for _, role := range []string{"scout", "orchestrator", "builder", "tester", "reviewer"} {
		for _, op := range []string{"get media services", "describe monitoring deployments grafana", "logs media fileshare-123 sidecar", "validate media apps/manifest.yaml", "get monitoring helmreleases"} {
			if _, err := k.requests("me/homelab", role, op); err != nil {
				t.Fatal(role, op, err)
			}
		}
		_, err := k.requests("me/homelab", role, "restart media fileshare")
		if (err == nil) != (role == "builder") {
			t.Fatal("restart", role, err)
		}
	}
	for _, op := range []string{"get media secrets", "get media pods --all-namespaces", "get other pods", "logs media pod --follow", "get media pods;id", "get media pods\nrestart media fileshare", "get media pods\nget media secrets", "exec media x", "delete media deployments", "restart media unknown", "restart monitoring fileshare", "apply media file.yaml", "validate media ../bad.yaml", "get media pods x -o"} {
		if _, err := k.requests("me/homelab", "builder", op); err == nil {
			t.Fatal(op)
		}
	}
	if _, err := k.requests("me/other", "builder", "get media pods"); err == nil {
		t.Fatal("unapproved repo")
	}
	k.Logs = false
	if _, err := k.requests("me/homelab", "builder", "logs media pod"); err == nil {
		t.Fatal("logs disabled")
	}
	k.Enabled = false
	if _, err := k.requests("me/homelab", "builder", "get media pods"); err == nil {
		t.Fatal("disabled")
	}
}

func TestKubernetesPermissions(t *testing.T) {
	root := t.TempDir()
	k := testKube(t, root)
	manifest, err := k.rbac()
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Items []struct {
			Kind     string
			Metadata struct{ Namespace string }
			Rules    []struct{ Verbs, Resources, ResourceNames []string }
		}
	}
	if err = json.Unmarshal(manifest, &list); err != nil {
		t.Fatal(err)
	}
	patches := 0
	for _, item := range list.Items {
		if strings.HasPrefix(item.Kind, "Cluster") {
			t.Fatal(item.Kind)
		}
		for _, rule := range item.Rules {
			for _, resource := range rule.Resources {
				if resource == "secrets" || resource == "pods/exec" || resource == "*" {
					t.Fatal(resource)
				}
			}
			for _, v := range rule.Verbs {
				if v == "patch" {
					patches++
					if item.Metadata.Namespace != "media" || strings.Join(rule.Resources, ",") != "deployments" || strings.Join(rule.ResourceNames, ",") != "fileshare" {
						t.Fatal(rule)
					}
				} else if v != "get" && v != "list" {
					t.Fatal(v)
				}
			}
		}
	}
	if patches != 1 {
		t.Fatal(patches)
	}
	path := filepath.Join(root, "config.toml")
	if err := updateSettings(path, map[string]any{"kubernetes": k}); err != nil {
		t.Fatal(err)
	}
	var cfg Config
	if _, err := toml.DecodeFile(path, &cfg); err != nil || !cfg.Kubernetes.active("me/homelab") || !cfg.Kubernetes.Write {
		t.Fatal(err, cfg)
	}
}

func TestBrokeredKubectl(t *testing.T) {
	dir := t.TempDir()
	k := testKube(t, dir)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	const fake = `#!/bin/sh
set -eu
test "$1" = --kubeconfig && test "$2" = "$PWD/bot.yaml" && test "$4" = test && test "$6" = media || exit 17
shift 7
case "$1" in
 logs) printf 'healthy\npassword=my-sensitive-value\n';;
 rollout) echo "$*" > writes ;;
 create) cat ;;
 apply) cat > writes ;;
 *) exit 18 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(fake), 0700); err != nil {
		t.Fatal(err)
	}
	runRequest := func(line string, yes bool) (string, error) {
		req, err := k.requests("me/homelab", "builder", line)
		if err != nil {
			return "", err
		}
		return k.execute(context.Background(), dir, req[0], func(action string, data []byte) bool {
			if !strings.HasSuffix(action, "media/fileshare") {
				t.Fatal(action)
			}
			return yes
		})
	}
	out, err := runRequest("logs media pod", false)
	if err != nil || !strings.Contains(out, "healthy") || strings.Contains(out, "my-sensitive-value") {
		t.Fatal(out, err)
	}
	if _, err = runRequest("restart media fileshare", false); !errors.Is(err, errKubeDeclined) {
		t.Fatal(err)
	}
	writes := filepath.Join(dir, "writes")
	if _, err = os.Stat(writes); !os.IsNotExist(err) {
		t.Fatal("unapproved restart")
	}
	if _, err = runRequest("restart media fileshare", true); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(writes); strings.TrimSpace(string(b)) != "rollout restart deployment.apps/fileshare" {
		t.Fatal(string(b))
	}
	k.Mode = "direct"
	manifest := `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"namespace":"media","name":"fileshare"}}`
	path := filepath.Join(dir, "test.json")
	for _, bad := range []string{strings.Replace(manifest, "media", "monitoring", 1), strings.Replace(manifest, "fileshare", "wrong", 1), strings.Replace(manifest, "Deployment", "Secret", 1), manifest + manifest} {
		if err = os.WriteFile(path, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err = runRequest("apply media test.json", true); err == nil {
			t.Fatal(bad)
		}
	}
	if err = os.WriteFile(path, []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = runRequest("apply media test.json", false); !errors.Is(err, errKubeDeclined) {
		t.Fatal(err)
	}
	if _, err = runRequest("apply media test.json", true); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(writes); string(b) != manifest {
		t.Fatal(string(b))
	}
}

func TestKubeLogin(t *testing.T) {
	dir := t.TempDir()
	k := testKube(t, dir)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	const fake = `#!/bin/sh
set -eu
case "$*" in
 "--context test --request-timeout=20s config view "*) printf 'https://test.invalid\nY2E=' ;;
 "--context test --request-timeout=20s -n ticket-to-pr create token ticket-to-pr --duration=1h") echo fake-test-credential ;;
 *) exit 5 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(fake), 0700); err != nil {
		t.Fatal(err)
	}
	if err := k.login(); err == nil {
		t.Fatal("overwrote unrelated config")
	}
	if err := os.Remove(k.Kubeconfig); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := k.login(); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(k.Kubeconfig)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatal(info, err)
		}
		data, err := os.ReadFile(k.Kubeconfig)
		if err != nil || !json.Valid(data) || !strings.Contains(string(data), "fake-test-credential") || !strings.Contains(string(data), `"current-context":"test"`) {
			t.Fatal("wrong bot kubeconfig")
		}
	}
}
