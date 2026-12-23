// SPDX-License-Identifier: Apache-2.0

package software

import (
	"os"
	"path"

	"github.com/hashgraph/solo-weaver/internal/network"
	"github.com/hashgraph/solo-weaver/internal/templates"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/joomcode/errorx"
)

const (
	CiliumBinaryName     = "cilium"
	ciliumConfigFileName = "cilium-config.yaml"
	ciliumTemplateFile   = "files/cilium/cilium-config.yaml"
)

type ciliumInstaller struct {
	*baseInstaller
}

// NewCiliumInstaller creates a new installer for Cilium
func NewCiliumInstaller(opts ...InstallerOption) (Software, error) {
	bi, err := newBaseInstaller("cilium", opts...)
	if err != nil {
		return nil, err
	}

	ci := &ciliumInstaller{
		baseInstaller: bi,
	}

	ci.verifyConfigured = ci.verifySandboxConfigs

	return ci, nil
}

// Configure configures the cilium after installation
func (ci *ciliumInstaller) Configure() error {
	// Create the symlink for the cilium binary
	err := ci.baseInstaller.performConfiguration()
	if err != nil {
		return err
	}

	// Setup cilium configuration file
	err = ci.createCiliumConfigFile()
	if err != nil {
		return err
	}

	// Record configured state
	return ci.recordConfigured()
}

// RemoveConfiguration restores the cilium binary and configuration files to their original state
func (ci *ciliumInstaller) RemoveConfiguration() error {
	// Remove cilium-config.yaml configuration file
	configPath := ci.getCiliumConfigPath()
	err := ci.fileManager.RemoveAll(configPath)
	if err != nil {
		return errorx.IllegalState.Wrap(err, "failed to remove cilium-config.yaml file at %s", configPath)
	}

	// Call base implementation to cleanup symlinks
	err = ci.baseInstaller.performConfigurationRemoval()
	if err != nil {
		return errorx.IllegalState.Wrap(err, "failed to restore cilium binary configuration")
	}

	// Remove configured state
	_ = ci.clearConfigured()

	return nil
}

// getCiliumConfigPath returns the path to the cilium-config.yaml configuration file
func (ci *ciliumInstaller) getCiliumConfigPath() string {
	return path.Join(ci.getConfigurationDir(), ciliumConfigFileName)
}

// getConfigurationDir returns the path to the weaver configuration directory
func (ci *ciliumInstaller) getConfigurationDir() string {
	return path.Join(models.Paths().SandboxDir, "etc", "weaver")
}

// renderCiliumConfig renders the embedded cilium-config template with the host's
// machine IP and sandbox dir. Shared by install-time Configure() and the startup
// migration that re-applies the template to already-provisioned clusters.
func renderCiliumConfig() (string, error) {
	machineIp, err := network.GetMachineIP()
	if err != nil {
		return "", errorx.IllegalState.Wrap(err, "failed to get machine IP address")
	}

	return RenderCiliumConfig(machineIp, models.Paths().SandboxDir)
}

// RenderCiliumConfig renders the embedded cilium-config template for an API
// server at machineIP and the sandbox at sandboxDir. An empty sandboxDir gives
// the standard host paths, such as /opt/cni/bin.
func RenderCiliumConfig(machineIP, sandboxDir string) (string, error) {
	if machineIP == "" {
		return "", errorx.IllegalArgument.New("machine IP must be set")
	}
	tmplData := struct {
		SandboxDir string
		MachineIP  string
	}{
		SandboxDir: sandboxDir,
		MachineIP:  machineIP,
	}

	rendered, err := templates.Render(ciliumTemplateFile, tmplData)
	if err != nil {
		return "", errorx.IllegalState.Wrap(err, "failed to render cilium configuration template")
	}

	return rendered, nil
}

// CiliumConfigPath returns the canonical path of the rendered cilium-config.yaml
// in the weaver sandbox.
func CiliumConfigPath() string {
	return path.Join(models.Paths().SandboxDir, "etc", "weaver", ciliumConfigFileName)
}

// ReconfigureCiliumConfig re-renders cilium-config.yaml from the embedded template
// to its canonical sandbox path and returns that path. Used by the startup
// migration that re-applies the updated template to already-provisioned clusters
// whose Configure()/IsConfigured guard would otherwise skip it.
func ReconfigureCiliumConfig() (string, error) {
	rendered, err := renderCiliumConfig()
	if err != nil {
		return "", err
	}

	configurationDir := path.Join(models.Paths().SandboxDir, "etc", "weaver")
	if err := os.MkdirAll(configurationDir, 0o755); err != nil {
		return "", errorx.IllegalState.Wrap(err, "failed to create cilium configuration directory %s", configurationDir)
	}

	configPath := CiliumConfigPath()
	if err := os.WriteFile(configPath, []byte(rendered), 0o644); err != nil {
		return "", errorx.IllegalState.Wrap(err, "failed to write cilium configuration file %s", configPath)
	}

	return configPath, nil
}

// createCiliumConfigFile creates the cilium configuration file from template
func (ci *ciliumInstaller) createCiliumConfigFile() error {
	rendered, err := renderCiliumConfig()
	if err != nil {
		return err
	}

	configurationDir := ci.getConfigurationDir()
	// Create the configuration directory if it doesn't exist
	err = ci.fileManager.CreateDirectory(configurationDir, true)
	if err != nil {
		return errorx.IllegalState.Wrap(err, "failed to create cilium configuration directory")
	}

	// write the configuration file
	configFilePath := ci.getCiliumConfigPath()
	err = ci.fileManager.WriteFile(configFilePath, []byte(rendered))
	if err != nil {
		return errorx.IllegalState.Wrap(err, "failed to write cilium configuration file")
	}

	return nil
}

// verifySandboxConfigs overrides the base implementation to verify the cilium-config.yaml
// file exists at the expected path in the sandbox after Configure() has been called.
func (ci *ciliumInstaller) verifySandboxConfigs() (models.StringMap, error) {
	meta := models.NewStringMap()
	configPath := ci.getCiliumConfigPath()

	_, exists, err := ci.fileManager.PathExists(configPath)
	if err != nil {
		return nil, errorx.IllegalState.Wrap(err, "failed to check cilium config file at %s", configPath)
	}
	if !exists {
		return nil, errorx.IllegalState.New("cilium config file is missing at %s", configPath)
	}
	meta.Set("configPath", configPath)

	return meta, nil
}
