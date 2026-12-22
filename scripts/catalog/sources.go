// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/joomcode/errorx"
	"helm.sh/helm/v3/pkg/cli"

	"github.com/hashgraph/solo-weaver/internal/workflows/steps"
	"github.com/hashgraph/solo-weaver/pkg/helm"
	"github.com/hashgraph/solo-weaver/pkg/semver"
	"github.com/hashgraph/solo-weaver/pkg/software"
)

const (
	swaggerURL      = "https://raw.githubusercontent.com/kubernetes/kubernetes/v%s/api/openapi-spec/swagger.json"
	swaggerTimeout  = 2 * time.Minute
	swaggerMaxSize  = 64 << 20
	swaggerAttempts = 3
	swaggerBackoff  = 2 * time.Second
)

// newChartSource returns the network-backed chart source. Helm's config, cache
// and data dirs point into workdir, so the caller's own Helm repositories are
// neither read nor changed. The registry login stays the caller's, so a
// private OCI chart pulls after `task registry:login:ghcr`.
func newChartSource(workdir string) (chartSource, error) {
	registryConfig := cli.New().RegistryConfig
	for key, dir := range map[string]string{
		"HELM_CONFIG_HOME":       filepath.Join(workdir, "config"),
		"HELM_CACHE_HOME":        filepath.Join(workdir, "cache"),
		"HELM_DATA_HOME":         filepath.Join(workdir, "data"),
		"HELM_REPOSITORY_CONFIG": filepath.Join(workdir, "config", "repositories.yaml"),
		"HELM_REPOSITORY_CACHE":  filepath.Join(workdir, "cache", "repository"),
		"HELM_REGISTRY_CONFIG":   registryConfig,
	} {
		if err := os.Setenv(key, dir); err != nil {
			return chartSource{}, errorx.ExternalError.Wrap(err, "set %s", key)
		}
	}
	hm, err := helm.NewManager()
	if err != nil {
		return chartSource{}, err
	}
	p := &chartPuller{hm: hm, dir: filepath.Join(workdir, "charts"), repos: map[string]string{}}
	return chartSource{
		pull:          p.pull,
		swagger:       fetchSwagger,
		values:        steps.ChartValues,
		reusesRelease: steps.ChartReusesReleaseValues,
	}, nil
}

type chartPuller struct {
	hm    helm.Manager
	dir   string
	repos map[string]string // alias -> URL already added
}

// pull adds the chart's classic repo once, then pulls and checks its digest.
func (p *chartPuller) pull(c software.ChartMetadata, version string) (string, error) {
	if c.Type == software.ChartTypeClassic {
		alias, _, _ := strings.Cut(c.Chart, "/")
		if url, ok := p.repos[alias]; ok && url != c.Repo {
			return "", errorx.IllegalState.New("repo alias %q is both %s and %s", alias, url, c.Repo)
		}
		if _, ok := p.repos[alias]; !ok {
			if _, err := p.hm.AddRepo(alias, c.Repo, helm.RepoAddOptions{}); err != nil {
				return "", err
			}
			p.repos[alias] = c.Repo
		}
	}
	cv, ok := c.Versions[software.Version(version)]
	if !ok {
		return "", errorx.IllegalArgument.New("%s has no version %s", c.Name, version)
	}
	return p.hm.PullAndVerify(context.Background(), p.dir, c.Chart, version, cv.Algorithm, cv.Value)
}

// fetchSwagger downloads swagger.json at Kubernetes tag v<kubeVersion>.
func fetchSwagger(kubeVersion string) ([]byte, error) {
	if _, err := semver.NewSemver(kubeVersion); err != nil {
		return nil, errorx.IllegalArgument.Wrap(err, "kube version %q", kubeVersion)
	}
	return getWithRetry(fmt.Sprintf(swaggerURL, kubeVersion), swaggerAttempts, swaggerBackoff)
}

// getWithRetry GETs url up to attempts times, waiting backoff times the
// attempt number between tries. Only a transport error, a 429 or a 5xx is
// tried again.
func getWithRetry(url string, attempts int, backoff time.Duration) ([]byte, error) {
	if attempts < 1 || backoff < 0 {
		return nil, errorx.IllegalArgument.New("attempts %d must be at least 1 and backoff %s not negative", attempts, backoff)
	}
	ctx, cancel := context.WithTimeout(context.Background(), swaggerTimeout)
	defer cancel()
	var err error
	for i := range attempts {
		if i > 0 {
			select {
			case <-ctx.Done():
				return nil, err
			case <-time.After(backoff * time.Duration(i)):
			}
		}
		var raw []byte
		var retry bool
		raw, retry, err = getOnce(ctx, url)
		if err == nil || !retry {
			return raw, err
		}
	}
	return nil, err
}

// getOnce GETs url and reports whether a failure is worth trying again.
func getOnce(ctx context.Context, url string) ([]byte, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, false, errorx.IllegalArgument.Wrap(err, "request %s", url)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, true, errorx.ExternalError.Wrap(err, "get %s", url)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		retry := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= http.StatusInternalServerError
		return nil, retry, errorx.ExternalError.New("get %s: %s", url, resp.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, swaggerMaxSize))
	if err != nil {
		return nil, true, errorx.ExternalError.Wrap(err, "read %s", url)
	}
	return raw, false, nil
}
