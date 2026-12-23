package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const kubeAccount = "ticket-to-pr"

func (k Kubernetes) rbac() ([]byte, error) {
	if err := k.validate(); err != nil {
		return nil, err
	}
	type object = map[string]any
	const group = "rbac.authorization.k8s.io"
	list := []object{
		{"apiVersion": "v1", "kind": "Namespace", "metadata": object{"name": kubeAccount}},
		{"apiVersion": "v1", "kind": "ServiceAccount", "metadata": object{"name": kubeAccount, "namespace": kubeAccount}, "automountServiceAccountToken": false},
	}
	for _, ns := range k.Namespaces {
		core := []string{"pods", "services", "events"}
		if k.Logs {
			core = append(core, "pods/log")
		}
		rules := []object{}
		for _, r := range []struct {
			group     string
			resources []string
		}{
			{"", core}, {"apps", []string{"deployments", "replicasets", "daemonsets", "statefulsets"}},
			{"batch", []string{"jobs", "cronjobs"}}, {"helm.toolkit.fluxcd.io", []string{"helmreleases"}},
		} {
			rules = append(rules, object{"apiGroups": []string{r.group}, "resources": r.resources, "verbs": []string{"get", "list"}})
		}
		if k.Write {
			var names []string
			for _, d := range k.Deployments {
				if name, ok := strings.CutPrefix(d, ns+"/"); ok {
					names = append(names, name)
				}
			}
			if len(names) > 0 {
				rules = append(rules, object{"apiGroups": []string{"apps"}, "resources": []string{"deployments"}, "resourceNames": names, "verbs": []string{"patch"}})
			}
		}
		meta := object{"namespace": ns, "name": kubeAccount}
		list = append(list, object{"apiVersion": group + "/v1", "kind": "Role", "metadata": meta, "rules": rules},
			object{"apiVersion": group + "/v1", "kind": "RoleBinding", "metadata": meta,
				"roleRef":  object{"kind": "Role", "name": kubeAccount, "apiGroup": group},
				"subjects": []object{{"kind": "ServiceAccount", "name": kubeAccount, "namespace": kubeAccount}}})
	}
	return json.MarshalIndent(object{"apiVersion": "v1", "kind": "List", "items": list}, "", "  ")
}

// Only setup and login use the operator's current kubeconfig, pinned to the configured context.
func (k Kubernetes) operator(stdin []byte, args ...string) ([]byte, error) {
	cmd := exec.Command("kubectl", append([]string{"--context", k.Context, "--request-timeout=20s"}, args...)...)
	cmd.Stdin = bytes.NewReader(stdin)
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("kubectl %s failed in context %q. Check the context and your access", args[0], k.Context)
	}
	return out, nil
}

func (k Kubernetes) login() error {
	path := expandUser(k.Kubeconfig)
	// Never overwrite another kubeconfig, even if configured by accident.
	if data, err := os.ReadFile(path); err == nil {
		var old struct{ Users []struct{ Name string } }
		if json.Unmarshal(data, &old) != nil || len(old.Users) != 1 || old.Users[0].Name != kubeAccount {
			return errors.New("refusing to overwrite an unrelated kubeconfig")
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	cluster, err := k.operator(nil, "config", "view", "--minify", "--flatten", "--raw", "-o", `jsonpath={.clusters[0].cluster.server}{"\n"}{.clusters[0].cluster.certificate-authority-data}`)
	if err != nil {
		return err
	}
	server, ca, _ := strings.Cut(string(cluster), "\n")
	u, err := url.Parse(server)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return errors.New("expected an HTTPS Kubernetes endpoint")
	}
	token, err := k.operator(nil, "-n", kubeAccount, "create", "token", kubeAccount, "--duration=1h")
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(token)) == "" {
		return errors.New("empty Kubernetes token")
	}
	type object = map[string]any
	conn := object{"server": server}
	if ca != "" {
		conn["certificate-authority-data"] = ca
	}
	data, err := json.Marshal(object{
		"apiVersion": "v1", "kind": "Config", "current-context": k.Context,
		"clusters": []object{{"name": kubeAccount, "cluster": conn}},
		"contexts": []object{{"name": k.Context, "context": object{"cluster": kubeAccount, "user": kubeAccount}}},
		"users":    []object{{"name": kubeAccount, "user": object{"token": strings.TrimSpace(string(token))}}},
	})
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".ticket-to-pr-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	fmt.Println("Saved a short-lived service account token. Renew with agentctl kube login.")
	return nil
}

func cmdKube(args []string) error {
	usage := errors.New("usage: agentctl kube setup [--dry-run] | login | status")
	if len(args) != 1 && !(len(args) == 2 && args[0] == "setup" && args[1] == "--dry-run") {
		return usage
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	k := cfg.Kubernetes
	if err = k.validate(); err != nil {
		return err
	}
	for _, repo := range k.Repos {
		if !contains(cfg.AllowedRepos, repo) {
			return fmt.Errorf("Kubernetes repository %q must be in allowed_repos", repo)
		}
	}
	fmt.Printf("Context %q, mode %s, repositories %v, namespaces %v, enabled %t\n", k.Context, k.Mode, k.Repos, k.Namespaces, k.Enabled)
	switch args[0] {
	case "setup":
		data, err := k.rbac()
		if err != nil {
			return err
		}
		fmt.Println(string(data))
		if len(args) == 2 {
			return nil
		}
		if k.Write {
			fmt.Printf("Deployment patch access for %v allows changes to the pod template. Treat the credential as sensitive.\n", k.Deployments)
		}
		expected := "setup " + k.Context
		fmt.Printf("Type %q to apply these permissions, issue a token and enable the integration: ", expected)
		reply, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil || strings.TrimSpace(reply) != expected {
			return errors.New("setup cancelled")
		}
		if _, err = k.operator(data, "apply", "-f", "-"); err != nil {
			return err
		}
		if err = k.login(); err != nil {
			return err
		}
	case "login":
		if err = k.login(); err != nil {
			return err
		}
	case "status":
	default:
		return usage
	}
	for _, ns := range k.Namespaces {
		if _, err = k.call(context.Background(), ns, nil, "auth", "can-i", "get", "pods"); err != nil {
			return fmt.Errorf("%s: %w", ns, err)
		}
		fmt.Println(ns, "pod access OK")
	}
	if args[0] == "setup" {
		k.Enabled = true
		if err = updateSettings(filepath.Join(appRoot, "config.local.toml"), map[string]any{"kubernetes": k}); err != nil {
			return err
		}
		fmt.Println("Kubernetes access enabled.")
	}
	return nil
}
