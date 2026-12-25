// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/joomcode/errorx"
)

// kindErrorLines is how much of kind's output a failure keeps; the rest is
// already in the log.
const kindErrorLines = 5

// kindClusterConfig turns off kind's CNI and kube-proxy: weaver's kubeadm
// skips kube-proxy and Cilium replaces it.
const kindClusterConfig = `kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
networking:
  disableDefaultCNI: true
  kubeProxyMode: "none"
nodes:
- role: control-plane
`

// kindCLI runs the kind and docker binaries. kind's own output goes to log.
type kindCLI struct {
	kind, docker string
	config       string
	log          io.Writer
}

// newKindCLI finds kind and docker on PATH and writes the cluster config into
// workdir.
func newKindCLI(workdir string, log io.Writer) (kindCluster, error) {
	kind, err := exec.LookPath("kind")
	if err != nil {
		return nil, errorx.IllegalState.Wrap(err, "kind is not on PATH; run task catalog:kind:install")
	}
	docker, err := exec.LookPath("docker")
	if err != nil {
		return nil, errorx.IllegalState.Wrap(err, "docker is not on PATH")
	}
	config := filepath.Join(workdir, "kind-cluster.yaml")
	if err := os.WriteFile(config, []byte(kindClusterConfig), 0o600); err != nil {
		return nil, errorx.ExternalError.Wrap(err, "write %s", config)
	}
	return kindCLI{kind: kind, docker: docker, config: config, log: log}, nil
}

// version returns the kind version, such as v0.33.0, from `kind version`
// ("kind v0.33.0 go1.25.0 linux/amd64").
func (k kindCLI) version() (string, error) {
	out, err := exec.Command(k.kind, "version").Output()
	if err != nil {
		return "", errorx.ExternalError.Wrap(err, "kind version")
	}
	return parseKindVersion(string(out))
}

func parseKindVersion(out string) (string, error) {
	fields := strings.Fields(out)
	if len(fields) < 2 || fields[0] != "kind" || !strings.HasPrefix(fields[1], "v") {
		return "", errorx.IllegalFormat.New("unexpected `kind version` output %q", strings.TrimSpace(out))
	}
	return fields[1], nil
}

// list returns the names of every kind cluster on the Docker host.
func (k kindCLI) list() ([]string, error) {
	out, err := exec.Command(k.kind, "get", "clusters").Output()
	if err != nil {
		return nil, errorx.ExternalError.Wrap(err, "kind get clusters")
	}
	return strings.Fields(string(out)), nil
}

func (k kindCLI) imageExists(image string) (bool, error) {
	out, err := exec.Command(k.docker, "image", "inspect", "--format", "{{.Id}}", image).CombinedOutput()
	if err == nil {
		return true, nil
	}
	if strings.Contains(string(out), "No such image") {
		return false, nil
	}
	return false, errorx.ExternalError.Wrap(err, "docker image inspect %s: %s", image, strings.TrimSpace(string(out)))
}

func (k kindCLI) buildImage(image, kubeVersion string) error {
	return k.run("build", "node-image", "--image", image, "v"+kubeVersion)
}

func (k kindCLI) create(name, image, kubeconfig string) error {
	return k.run("create", "cluster", "--name", name, "--image", image, "--config", k.config, "--kubeconfig", kubeconfig)
}

// delete passes --kubeconfig so kind never edits the caller's own kubeconfig.
func (k kindCLI) delete(name, kubeconfig string) error {
	return k.run("delete", "cluster", "--name", name, "--kubeconfig", kubeconfig)
}

// run runs kind, sends its output to the log and keeps the last of it for
// the error.
func (k kindCLI) run(args ...string) error {
	var tail bytes.Buffer
	cmd := exec.Command(k.kind, args...)
	cmd.Stdout = k.log
	cmd.Stderr = io.MultiWriter(k.log, &tail)
	if err := cmd.Run(); err != nil {
		return errorx.ExternalError.Wrap(err, "kind %s: %s", strings.Join(args, " "), lastLines(tail.String(), kindErrorLines))
	}
	return nil
}

// lastLines returns the last n non-empty lines of out.
func lastLines(out string, n int) string {
	var lines []string
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
