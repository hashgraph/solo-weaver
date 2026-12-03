// SPDX-License-Identifier: Apache-2.0

package software

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/automa-saga/logx"

	"github.com/hashgraph/solo-weaver/internal/templates"
	"github.com/hashgraph/solo-weaver/internal/tomlx"
	"github.com/hashgraph/solo-weaver/pkg/fsx"
	"github.com/hashgraph/solo-weaver/pkg/hardware"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/joomcode/errorx"
)

const (
	CrioBinaryName = "crio"
	// CrioArtifactName is the cri-o catalog entry name (bundles crio, crun,
	// conmon, runc, ...).
	CrioArtifactName = "cri-o"
	CrioServiceName  = "crio"

	// File names - extracted as constants to avoid duplication
	CrioConfFile          = "10-crio.conf"
	CrioServiceFile       = "crio.service"
	PolicyJsonFile        = "policy.json"
	CrictlYamlFile        = "crictl.yaml"
	CrioUmountConfFile    = "crio-umount.conf"
	CrioConfDisabledFile  = "10-crio-bridge.conflist.disabled"
	CrioConf5File         = "crio.conf.5"
	CrioConfd5File        = "crio.conf.d.5"
	Crio8File             = "crio.8"
	CrioFishFile          = "crio.fish"
	RegistriesConfFile    = "registries.conf"
	CrioInstallFile       = ".crio-install"
	CrioDefaultConfigFile = "crio"

	// CrioServiceDropInDir is the systemd drop-in directory for crio.service.
	CrioServiceDropInDir = "crio.service.d"
	// CrioSocketDropInFile is the drop-in that bridges cri-o's sandbox API socket
	// to the default /var/run/crio/crio.sock path that vendored cAdvisor dials
	// with a hardcoded const, so kubelet's eviction manager can register the
	// "crio-images" imagefs label. See issue #22.
	CrioSocketDropInFile = "10-sandbox-socket.conf"

	// crioSocketDropInTemplate is the embedded template rendered into
	// CrioSocketDropInFile; its {{.SandboxSocket}} placeholder is filled with the
	// sandbox crio.sock path. See issue #22.
	crioSocketDropInTemplate = "files/crio/10-sandbox-socket.conf"

	// defaultCrioSocketDir / defaultCrioSocketPath are the hardcoded path that
	// vendored cAdvisor dials; the socket-bridge symlinks the sandbox socket here.
	// See issue #22.
	defaultCrioSocketDir  = "/var/run/crio"
	defaultCrioSocketPath = "/var/run/crio/crio.sock"

	// Directory names
	ContribDir = "contrib/"
)

var (
	etcContainersFolder = "/etc/containers"

	// Standard Linux directory paths matching shell script
	etcDir       = "/etc"
	optDir       = "/opt"
	usrDir       = "/usr"
	usrBinDir    = filepath.Join(usrDir, "bin")
	userLocalDir = filepath.Join(usrDir, "local")
	libexecDir   = filepath.Join(usrDir, "libexec")

	// Derived paths
	libexecCrioDir = filepath.Join(libexecDir, "crio")
	binDir         = filepath.Join(userLocalDir, "bin")
	shareDir       = filepath.Join(userLocalDir, "share")
	manDir         = filepath.Join(shareDir, "man")
	man5Dir        = filepath.Join(manDir, "man5")
	man8Dir        = filepath.Join(manDir, "man8")
	ociDir         = filepath.Join(shareDir, "oci-umount", "oci-umount.d")
	bashInstallDir = filepath.Join(shareDir, "bash-completion", "completions")
	fishInstallDir = filepath.Join(shareDir, "fish", "completions")
	zshInstallDir  = filepath.Join(shareDir, "zsh", "site-functions")
	userSystemdDir = filepath.Join(usrDir, "lib", "systemd", "system")

	cniDir                       = filepath.Join(etcDir, "cni", "net.d")
	optCniBinDir                 = filepath.Join(optDir, "cni", "bin")
	etcCrioDir                   = filepath.Join(etcDir, "crio")
	crioConfdDir                 = filepath.Join(etcCrioDir, "crio.conf.d")
	containersDir                = filepath.Join(etcDir, "containers")
	containersRegistriesConfdDir = filepath.Join(containersDir, "registries.conf.d")
)

// GetRegistriesConfPath returns the full path to the registries.conf file in the sandbox
// This is used by tests to install custom registry mirror configuration
func GetRegistriesConfPath() string {
	return filepath.Join(models.Paths().SandboxDir, containersRegistriesConfdDir, RegistriesConfFile)
}

type crioInstaller struct {
	*baseInstaller
	tomlManager *tomlx.TomlConfigManager
}

func NewCrioInstaller(opts ...InstallerOption) (Software, error) {
	bi, err := newBaseInstaller(CrioArtifactName, opts...)
	if err != nil {
		return nil, err
	}

	ci := &crioInstaller{
		baseInstaller: bi,
		tomlManager:   tomlx.NewTomlConfigManager(),
	}

	ci.verifyInstalled = ci.verifySandboxBinaries
	ci.verifyConfigured = ci.verifySandboxConfigs

	return ci, nil
}

// crioPathBinaries are the cri-o binaries symlinked into models.SystemBinDir.
var crioPathBinaries = []string{"crio", "crictl"}

// crioInstalledBinaryPaths maps each cri-o binary basename to its install path
// under destDir: runtime helpers under libexec/crio, crio/pinns/crictl under the
// bin dir. Shared by Install and VerifyExecutables so their layouts never drift.
func crioInstalledBinaryPaths(destDir string) map[string]string {
	return map[string]string{
		"conmon":   filepath.Join(destDir, libexecCrioDir, "conmon"),
		"conmonrs": filepath.Join(destDir, libexecCrioDir, "conmonrs"),
		"crun":     filepath.Join(destDir, libexecCrioDir, "crun"),
		"runc":     filepath.Join(destDir, libexecCrioDir, "runc"),
		"crio":     filepath.Join(destDir, binDir, "crio"),
		"pinns":    filepath.Join(destDir, binDir, "pinns"),
		"crictl":   filepath.Join(destDir, binDir, "crictl"),
	}
}

// Install installs cri-o emulating the same steps performed by the `install` file under the compressed file
// DESTDIR="${SANDBOX_DIR}" SYSTEMDDIR="/usr/lib/systemd/system" sudo -E "$(command -v bash)" ./install
func (ci *crioInstaller) Install() error {
	// Variables matching the shell script structure
	srcDir := path.Join(ci.extractFolder(), "cri-o")
	destDir := models.Paths().SandboxDir

	// Ensure directories exist
	dirs := []string{
		//install $SELINUX -d -m 755 "$DESTDIR$CNIDIR"
		//install $SELINUX -D -m 644 -t "$DESTDIR$CNIDIR" contrib/10-crio-bridge.conflist.disabled
		//install $SELINUX -D -m 644 -t "$DESTDIR$ETCDIR" etc/crictl.yaml
		cniDir,

		//install $SELINUX -D -m 755 -t "$DESTDIR$OPT_CNI_BIN_DIR" cni-plugins/*
		optCniBinDir,

		//install $SELINUX -d -m 755 "$DESTDIR$LIBEXEC_CRIO_DIR"
		//install $SELINUX -D -m 755 -t "$DESTDIR$LIBEXEC_CRIO_DIR" bin/conmon
		//install $SELINUX -D -m 755 -t "$DESTDIR$LIBEXEC_CRIO_DIR" bin/conmonrs
		//install $SELINUX -D -m 755 -t "$DESTDIR$LIBEXEC_CRIO_DIR" bin/crun
		//install $SELINUX -D -m 755 -t "$DESTDIR$LIBEXEC_CRIO_DIR" bin/runc
		libexecCrioDir,

		//install $SELINUX -d -m 755 "$DESTDIR$BASHINSTALLDIR"
		//install $SELINUX -D -m 644 -t "$DESTDIR$BASHINSTALLDIR" completions/bash/crio
		bashInstallDir,

		//install $SELINUX -d -m 755 "$DESTDIR$FISHINSTALLDIR"
		//install $SELINUX -D -m 644 -t "$DESTDIR$FISHINSTALLDIR" completions/fish/crio.fish
		fishInstallDir,

		//install $SELINUX -d -m 755 "$DESTDIR$ZSHINSTALLDIR"
		//install $SELINUX -D -m 644 -t "$DESTDIR$ZSHINSTALLDIR" completions/zsh/_crio
		zshInstallDir,

		//install $SELINUX -d -m 755 "$DESTDIR$CONTAINERS_REGISTRIES_CONFD_DIR"
		//install $SELINUX -D -m 644 -t "$DESTDIR$CONTAINERS_REGISTRIES_CONFD_DIR" contrib/registries.conf
		containersRegistriesConfdDir,

		//install $SELINUX -D -m 755 -t "$DESTDIR$BINDIR" bin/crio
		//install $SELINUX -D -m 755 -t "$DESTDIR$BINDIR" bin/pinns
		//install $SELINUX -D -m 755 -t "$DESTDIR$BINDIR" bin/crictl
		binDir,

		//install $SELINUX -D -m 644 -t "$DESTDIR$OCIDIR" etc/crio-umount.conf
		ociDir,

		//install $SELINUX -D -m 644 -t "$DESTDIR$SYSCONFIGDIR" etc/crio
		getSysconfigDir(),

		//install $SELINUX -D -m 644 -t "$DESTDIR$ETC_CRIO_DIR" contrib/policy.json
		//install $SELINUX -D -m 644 -t "$DESTDIR$ETC_CRIO_DIR/crio.conf.d" etc/10-crio.conf
		crioConfdDir,

		//install $SELINUX -D -m 644 -t "$DESTDIR$MANDIR/man5" man/crio.conf.5
		//install $SELINUX -D -m 644 -t "$DESTDIR$MANDIR/man5" man/crio.conf.d.5
		man5Dir,

		//install $SELINUX -D -m 644 -t "$DESTDIR$MANDIR/man8" man/crio.8
		man8Dir,

		//install $SELINUX -D -m 644 -t "$DESTDIR$SYSTEMDDIR" contrib/crio.service
		userSystemdDir,
	}
	for _, d := range dirs {
		err := ci.fileManager.CreateDirectory(filepath.Join(destDir, d), true)
		if err != nil {
			return NewInstallationError(err, ci.software.Name, ci.versionToBeInstalled)
		}
	}

	// Copy CNI plugins
	err := ci.copyCNIPlugins(srcDir, filepath.Join(destDir, optCniBinDir))
	if err != nil {
		return NewInstallationError(err, ci.software.Name, ci.versionToBeInstalled)
	}

	// Copy binary files
	//install $SELINUX -D -m 755 -t "$DESTDIR$LIBEXEC_CRIO_DIR" bin/conmon
	//install $SELINUX -D -m 755 -t "$DESTDIR$LIBEXEC_CRIO_DIR" bin/conmonrs
	//install $SELINUX -D -m 755 -t "$DESTDIR$LIBEXEC_CRIO_DIR" bin/crun
	//install $SELINUX -D -m 755 -t "$DESTDIR$LIBEXEC_CRIO_DIR" bin/runc
	//install $SELINUX -D -m 755 -t "$DESTDIR$BINDIR" bin/crio
	//install $SELINUX -D -m 755 -t "$DESTDIR$BINDIR" bin/pinns
	//install $SELINUX -D -m 755 -t "$DESTDIR$BINDIR" bin/crictl
	binaries := crioInstalledBinaryPaths(destDir)
	for src, dst := range binaries {
		err := ci.installFile(filepath.Join(srcDir, "bin", src), dst, models.DefaultDirOrExecPerm)
		if err != nil {
			return NewInstallationError(err, ci.software.Name, ci.versionToBeInstalled)
		}
	}

	// Copy config files
	//install $SELINUX -D -m 644 -t "$DESTDIR$CNIDIR" contrib/10-crio-bridge.conflist.disabled
	//install $SELINUX -D -m 644 -t "$DESTDIR$ETCDIR" etc/crictl.yaml
	//install $SELINUX -D -m 644 -t "$DESTDIR$OCIDIR" etc/crio-umount.conf
	//install $SELINUX -D -m 644 -t "$DESTDIR$SYSCONFIGDIR" etc/crio
	//install $SELINUX -D -m 644 -t "$DESTDIR$ETC_CRIO_DIR" contrib/policy.json
	//install $SELINUX -D -m 644 -t "$DESTDIR$ETC_CRIO_DIR/crio.conf.d" etc/10-crio.conf
	//install $SELINUX -D -m 644 -t "$DESTDIR$MANDIR/man5" man/crio.conf.5
	//install $SELINUX -D -m 644 -t "$DESTDIR$MANDIR/man5" man/crio.conf.d.5
	//install $SELINUX -D -m 644 -t "$DESTDIR$MANDIR/man8" man/crio.8
	//install $SELINUX -D -m 644 -t "$DESTDIR$BASHINSTALLDIR" completions/bash/crio
	//install $SELINUX -D -m 644 -t "$DESTDIR$FISHINSTALLDIR" completions/fish/crio.fish
	//install $SELINUX -D -m 644 -t "$DESTDIR$ZSHINSTALLDIR" completions/zsh/_crio
	//install $SELINUX -D -m 644 -t "$DESTDIR$SYSTEMDDIR" contrib/crio.service
	//install $SELINUX -D -m 644 -t "$DESTDIR$CONTAINERS_REGISTRIES_CONFD_DIR" contrib/registries.conf
	configs := crioReleaseConfigs(destDir)
	for src, dst := range configs {
		// if dst doesn't exist then copy the file
		_, exists, _ := ci.fileManager.PathExists(dst)
		if !exists {
			if err = ci.installFile(filepath.Join(srcDir, src), dst, models.DefaultFilePerm); err != nil {
				return NewInstallationError(err, ci.software.Name, ci.versionToBeInstalled)
			}
		}
	}

	// Record installed state
	return ci.recordInstalled()
}

// crioReleaseConfigs maps each config file of the release archive to where
// Install puts it under destDir. Install copies one only when it is missing,
// so an operator's or Configure's later changes survive a re-run.
func crioReleaseConfigs(destDir string) map[string]string {
	return map[string]string{
		ContribDir + CrioConfDisabledFile:  filepath.Join(destDir, cniDir, CrioConfDisabledFile),
		"etc/" + CrictlYamlFile:            filepath.Join(destDir, etcDir, CrictlYamlFile),
		"etc/" + CrioUmountConfFile:        filepath.Join(destDir, ociDir, CrioUmountConfFile),
		"etc/" + CrioDefaultConfigFile:     filepath.Join(destDir, getSysconfigDir(), CrioDefaultConfigFile),
		ContribDir + PolicyJsonFile:        filepath.Join(destDir, etcCrioDir, PolicyJsonFile),
		"etc/" + CrioConfFile:              filepath.Join(destDir, crioConfdDir, CrioConfFile),
		"man/" + CrioConf5File:             filepath.Join(destDir, man5Dir, CrioConf5File),
		"man/" + CrioConfd5File:            filepath.Join(destDir, man5Dir, CrioConfd5File),
		"man/" + Crio8File:                 filepath.Join(destDir, man8Dir, Crio8File),
		"completions/bash/crio":            filepath.Join(destDir, bashInstallDir, "crio"),
		"completions/fish/" + CrioFishFile: filepath.Join(destDir, fishInstallDir, CrioFishFile),
		"completions/zsh/_crio":            filepath.Join(destDir, zshInstallDir, "_crio"),
		ContribDir + CrioServiceFile:       filepath.Join(destDir, userSystemdDir, CrioServiceFile),
		ContribDir + RegistriesConfFile:    filepath.Join(destDir, containersRegistriesConfdDir, RegistriesConfFile),
	}
}

// CrioReleaseBackupDir is where an upgrade to version keeps the cri-o release
// it replaced.
func CrioReleaseBackupDir(version string) string {
	return filepath.Join(models.Paths().SandboxDir, "backup", "cri-o-before-"+version)
}

// MoveCrioReleaseAside moves the cri-o binaries and release config files from
// the sandbox into backupDir, so the next Install lays down another release's
// copies. Files are moved, not overwritten, because a running conmon holds its
// binary open. A file already in backupDir is kept, so a re-run after a failed
// install keeps the release that was there first.
//
// restore moves the release back, for an install that fails. settle, for an
// install that worked, drops the backed-up binaries and keeps the configs:
// Configure re-applies only our own settings, so an operator's changes are
// in backupDir.
func MoveCrioReleaseAside(backupDir string) (restore, settle func() error, err error) {
	sandbox := models.Paths().SandboxDir
	binaries := sortedPaths(crioInstalledBinaryPaths(sandbox))
	configs := sortedPaths(crioReleaseConfigs(sandbox))
	all := append(append([]string{}, binaries...), configs...)
	backupOf := func(p string) (string, error) {
		rel, err := filepath.Rel(sandbox, p)
		if err != nil || strings.HasPrefix(rel, "..") {
			return "", errorx.IllegalState.New("%s is not under the sandbox %s", p, sandbox)
		}
		return filepath.Join(backupDir, rel), nil
	}

	for _, p := range all {
		b, err := backupOf(p)
		if err != nil {
			return nil, nil, err
		}
		if err := moveAside(p, b); err != nil {
			return nil, nil, err
		}
	}

	restore = func() error {
		var errs []error
		for _, p := range all {
			b, err := backupOf(p)
			if err == nil {
				err = moveBack(b, p)
			}
			if err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}
	settle = func() error {
		for _, p := range binaries {
			b, err := backupOf(p)
			if err != nil {
				return err
			}
			if err := os.Remove(b); err != nil && !os.IsNotExist(err) {
				return errorx.IllegalState.Wrap(err, "failed to remove the backed-up %s", b)
			}
		}
		for _, p := range configs {
			b, err := backupOf(p)
			if err != nil {
				return err
			}
			if _, err := os.Lstat(b); err == nil {
				logx.As().Warn().Str("backupDir", backupDir).
					Msg("cri-o's config files now come from the new release, with solo-provisioner's settings applied again; " +
						"the previous files are in the backup directory, so re-apply any change of your own from there")
				break
			}
		}
		return nil
	}
	return restore, settle, nil
}

// moveAside moves p to b. When b already holds an earlier copy, p is removed
// instead, so the earlier copy is kept.
func moveAside(p, b string) error {
	if _, err := os.Lstat(p); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return errorx.IllegalState.Wrap(err, "failed to read %s", p)
	}
	if _, err := os.Lstat(b); err == nil {
		if err := os.Remove(p); err != nil {
			return errorx.IllegalState.Wrap(err, "failed to remove %s", p)
		}
		return nil
	} else if !os.IsNotExist(err) {
		return errorx.IllegalState.Wrap(err, "failed to read %s", b)
	}
	if err := os.MkdirAll(filepath.Dir(b), models.DefaultDirOrExecPerm); err != nil {
		return errorx.IllegalState.Wrap(err, "failed to create %s", filepath.Dir(b))
	}
	if err := os.Rename(p, b); err != nil {
		return errorx.IllegalState.Wrap(err, "failed to move %s to %s", p, b)
	}
	return nil
}

// moveBack moves b to p, replacing what p holds.
func moveBack(b, p string) error {
	if _, err := os.Lstat(b); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return errorx.IllegalState.Wrap(err, "failed to read %s", b)
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return errorx.IllegalState.Wrap(err, "failed to remove %s", p)
	}
	if err := os.MkdirAll(filepath.Dir(p), models.DefaultDirOrExecPerm); err != nil {
		return errorx.IllegalState.Wrap(err, "failed to create %s", filepath.Dir(p))
	}
	if err := os.Rename(b, p); err != nil {
		return errorx.IllegalState.Wrap(err, "failed to move %s back to %s", b, p)
	}
	return nil
}

func sortedPaths(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for _, p := range m {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}

// copyCNIPlugins copies all CNI plugin binaries from the cni-plugins directory
// Matching the shell script logic:
// install $SELINUX -D -m 755 -t "$DESTDIR$OPT_CNI_BIN_DIR" cni-plugins/*
func (ci *crioInstaller) copyCNIPlugins(srcDir, destDir string) error {
	cniPluginsDir := filepath.Join(srcDir, "cni-plugins")

	// Make sure the cni-plugins directory exists
	if _, exists, err := ci.fileManager.PathExists(cniPluginsDir); err != nil {
		return NewInstallationError(errorx.IllegalState.Wrap(err, "failed to check cni-plugins directory"), ci.software.Name, ci.versionToBeInstalled)
	} else if !exists {
		return NewInstallationError(errorx.IllegalState.New("cni-plugins directory not found in extracted archive"), ci.software.Name, ci.versionToBeInstalled)
	}

	entries, err := os.ReadDir(cniPluginsDir)
	if err != nil {
		return NewInstallationError(errorx.IllegalState.Wrap(err, "failed to read cni-plugins directory"), ci.software.Name, ci.versionToBeInstalled)
	}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		src := filepath.Join(cniPluginsDir, entry.Name())
		dst := filepath.Join(destDir, entry.Name())
		if err := ci.installFile(src, dst, models.DefaultDirOrExecPerm); err != nil {
			return NewInstallationError(err, ci.software.Name, ci.versionToBeInstalled)
		}
	}

	return nil
}

// getSysconfigDir returns the sysconfig directory for the current OS
// Unlike the shell install script, this function does not update the
// contents of the crio file because the file will be rewritten during
// Configure()
func getSysconfigDir() string {
	hostProfile := hardware.GetHostProfile()
	vendor := strings.ToLower(hostProfile.GetOSVendor())

	// Check if running on debian-based distribution
	if strings.Contains(vendor, "debian") || strings.Contains(vendor, "ubuntu") {
		return filepath.Join(etcDir, "default")
	}

	return filepath.Join(etcDir, "sysconfig")
}

// Configure configures the cri-o after installation
func (ci *crioInstaller) Configure() error {
	sandboxDir := models.Paths().SandboxDir

	// Patch crio.conf.d/10-crio.conf with adjusted paths
	err := ci.patchCrioConf(sandboxDir, binDir, libexecDir, etcCrioDir)
	if err != nil {
		return err
	}

	// Generate crio-install list using template
	err = ci.generateCrioInstallList(sandboxDir)
	if err != nil {
		return err
	}

	// Patch CRI-O systemd service file
	err = ci.patchServiceFile()
	if err != nil {
		return err
	}

	// Symlink CRI-O /etc/containers/registries.conf.d
	sandboxEtcContainerDir := path.Join(sandboxDir, etcContainersFolder)
	err = ci.fileManager.CreateSymbolicLink(sandboxEtcContainerDir, etcContainersFolder, true)
	if err != nil {
		return errorx.IllegalState.Wrap(err, "failed to create CRI-O symlink /etc/containers/registries.conf.d")
	}

	// Create the /etc/default/crio configuration file
	err = ci.generateEtcDefaultCrioConfigurationFile()
	if err != nil {
		return err
	}

	// Update CRI-O TOML configuration
	crioConfPath := getCrioConfPath()
	err = ci.updateCrioTomlConfig(crioConfPath)
	if err != nil {
		return errorx.IllegalState.Wrap(err, "failed to update CRI-O TOML configuration")
	}

	// Setup CRI-O Service SymLink
	systemdServicePath := filepath.Join(userSystemdDir, "crio.service")
	sandboxServicePath := getCrioServicePath()
	err = ci.fileManager.CreateSymbolicLink(sandboxServicePath, systemdServicePath, true)
	if err != nil {
		return errorx.IllegalState.Wrap(err, "failed to create CRI-O service symlink")
	}

	// Bridge the sandbox API socket to /var/run/crio/crio.sock for cAdvisor (issue #22)
	err = ci.configureCrioSocketDropIn()
	if err != nil {
		return err
	}

	if err = ci.linkCrioToHost(); err != nil {
		return err
	}

	// Record configured state
	return ci.recordConfigured()
}

// patchCrioConf updates the CRI-O configuration file with the correct paths in place
// Matching the shell script logic:
// sed -i 's;/usr/bin;'"$DESTDIR$BINDIR"';g' "$DESTDIR$ETC_CRIO_DIR/crio.conf.d/10-crio.conf"
// sed -i 's;/usr/libexec;'"$DESTDIR$LIBEXECDIR"';g' "$DESTDIR$ETC_CRIO_DIR/crio.conf.d/10-crio.conf"
// sed -i 's;/etc/crio;'"$DESTDIR$ETC_CRIO_DIR"';g' "$DESTDIR$ETC_CRIO_DIR/crio.conf.d/10-crio.conf"
func (ci *crioInstaller) patchCrioConf(destdir, bindir, libexecdir, etcdir string) error {
	confPath := getCrioConfPath()

	// Replace binary paths with sandbox path
	// Update the DESTDIR in the CRI-O configuration, matching shell script sed commands
	err := ci.replaceAllInFile(confPath, usrBinDir, filepath.Join(destdir, bindir))
	if err != nil {
		return errorx.IllegalState.Wrap(err, "failed to replace /usr/bin in crio.conf")
	}
	err = ci.replaceAllInFile(confPath, libexecDir, filepath.Join(destdir, libexecdir))
	if err != nil {
		return errorx.IllegalState.Wrap(err, "failed to replace /usr/libexec in crio.conf")
	}
	err = ci.replaceAllInFile(confPath, etcCrioDir, filepath.Join(destdir, etcdir))
	if err != nil {
		return errorx.IllegalState.Wrap(err, "failed to replace /etc/crio in crio.conf")
	}

	return nil
}

// getCrioConfPath returns the path to the 10-crio.conf file in the sandbox
func getCrioConfPath() string {
	return path.Join(models.Paths().SandboxDir, crioConfdDir, CrioConfFile)
}

// generateEtcDefaultCrioConfigurationFile generates the /etc/default/crio file in the sandbox
func (ci *crioInstaller) generateEtcDefaultCrioConfigurationFile() error {
	sandboxDir := models.Paths().SandboxDir

	// Generate the content using the shared logic
	crioConfigContent := ci.generateExpectedEtcDefaultCrioContent()

	err := os.WriteFile(filepath.Join(sandboxDir, "etc", "default", CrioDefaultConfigFile), []byte(crioConfigContent), models.DefaultFilePerm)
	if err != nil {
		return errorx.IllegalState.Wrap(err, "failed to create CRI-O default file")
	}

	return nil
}

// patchServiceFile patches the CRI-O systemd service file with sandbox paths in place
func (ci *crioInstaller) patchServiceFile() error {
	serviceFilePath := getCrioServicePath()

	// Patch the service file
	err := ci.replaceAllInFile(serviceFilePath, "/usr/local/bin/crio", filepath.Join(models.Paths().SandboxLocalBinDir, "crio"))
	if err != nil {
		return errorx.IllegalState.Wrap(err, "failed to patch crio.service file")
	}

	err = ci.replaceAllInFile(serviceFilePath, "/etc/sysconfig/crio", filepath.Join(models.Paths().SandboxDir, "etc", "default", CrioDefaultConfigFile))
	if err != nil {
		return errorx.IllegalState.Wrap(err, "failed to patch crio.service sysconfig path")
	}

	// Record checksum using base installer helper with absolute path
	return nil
}

// getCrioServicePath returns the path to the crio.service file in the sandbox
func getCrioServicePath() string {
	return path.Join(models.Paths().SandboxDir, "usr", "lib", "systemd", "system", CrioServiceFile)
}

// getCrioServiceDropInDir returns the crio.service.d drop-in directory in the sandbox.
func getCrioServiceDropInDir() string {
	return path.Join(models.Paths().SandboxDir, "usr", "lib", "systemd", "system", CrioServiceDropInDir)
}

// getCrioSocketDropInPath returns the path to the sandbox-socket drop-in file in the sandbox.
func getCrioSocketDropInPath() string {
	return path.Join(getCrioServiceDropInDir(), CrioSocketDropInFile)
}

// getSystemCrioServiceDropInDir returns the host crio.service.d drop-in directory.
func getSystemCrioServiceDropInDir() string {
	return path.Join(userSystemdDir, CrioServiceDropInDir)
}

// getSandboxCrioSocketPath returns the cri-o API socket path inside the sandbox.
// The socket-bridge drop-in and EnsureCrioSocketSymlink both target this path.
func getSandboxCrioSocketPath() string {
	return filepath.Join(models.Paths().SandboxDir, "var/run/crio/crio.sock")
}

// CrioInstalled reports whether cri-o is installed on this host, detected via its
// systemd unit symlink. Used by the startup socket-bridge migration to no-op on
// hosts without a cluster. See issue #22.
func CrioInstalled() (bool, error) {
	installer, err := NewCrioInstaller()
	if err != nil {
		return false, err
	}
	ci := installer.(*crioInstaller)
	_, exists, err := ci.fileManager.PathExists(filepath.Join(userSystemdDir, CrioServiceFile))
	return exists, err
}

// linkCrioToHost puts crio and crictl on PATH and links the crictl config to
// /etc/crictl.yaml, which crictl reads by default. pinns is internal to cri-o
// (pinns_path), so it is not linked. Safe to re-run.
func (ci *crioInstaller) linkCrioToHost() error {
	sandboxDir := models.Paths().SandboxDir
	for _, name := range crioPathBinaries {
		err := ci.fileManager.CreateSymbolicLink(
			filepath.Join(sandboxDir, binDir, name), filepath.Join(models.SystemBinDir, name), true)
		if err != nil {
			return errorx.IllegalState.Wrap(err, "failed to create %s symlink in %s", name, models.SystemBinDir)
		}
	}

	err := ci.fileManager.CreateSymbolicLink(
		filepath.Join(sandboxDir, etcDir, CrictlYamlFile), filepath.Join(etcDir, CrictlYamlFile), true)
	if err != nil {
		return errorx.IllegalState.Wrap(err, "failed to create /etc/%s symlink", CrictlYamlFile)
	}
	return nil
}

// CrioHostLinksPresent reports whether the crio and crictl PATH symlinks and the
// /etc/crictl.yaml link all exist, so the migration is idempotent. See issue #1026.
func CrioHostLinksPresent() (bool, error) {
	installer, err := NewCrioInstaller()
	if err != nil {
		return false, err
	}
	ci := installer.(*crioInstaller)
	paths := []string{filepath.Join(etcDir, CrictlYamlFile)}
	for _, name := range crioPathBinaries {
		paths = append(paths, filepath.Join(models.SystemBinDir, name))
	}
	for _, p := range paths {
		_, exists, err := ci.fileManager.PathExists(p)
		if err != nil || !exists {
			return false, err
		}
	}
	return true, nil
}

// LinkCrioToHost adds the missing crio/crictl host links on already-provisioned
// clusters whose IsConfigured guard would otherwise skip Configure(). See issue #1026.
func LinkCrioToHost() error {
	installer, err := NewCrioInstaller()
	if err != nil {
		return err
	}
	return installer.(*crioInstaller).linkCrioToHost()
}

// CrioSocketBridgePresent reports whether the cAdvisor socket-bridge drop-in host
// symlink already exists, so the migration is idempotent. See issue #22.
func CrioSocketBridgePresent() (bool, error) {
	installer, err := NewCrioInstaller()
	if err != nil {
		return false, err
	}
	ci := installer.(*crioInstaller)
	_, exists, err := ci.fileManager.PathExists(path.Join(getSystemCrioServiceDropInDir(), CrioSocketDropInFile))
	return exists, err
}

// ReconfigureCrioSocketDropIn writes the socket-bridge drop-in file and host
// symlink for already-provisioned clusters whose IsConfigured guard would
// otherwise skip Configure(). It reuses the same template render + write path as
// a fresh install, so the drop-in content has a single source of truth. See issue #22.
func ReconfigureCrioSocketDropIn() error {
	installer, err := NewCrioInstaller()
	if err != nil {
		return err
	}
	return installer.(*crioInstaller).configureCrioSocketDropIn()
}

// EnsureCrioSocketSymlink creates the default-path symlink
// /var/run/crio/crio.sock -> <sandbox>/var/run/crio/crio.sock immediately, so
// vendored cAdvisor finds the socket on its next sync without restarting the
// running runtime. This mirrors what the drop-in's ExecStartPost does on start;
// the migration does it directly to avoid a crio restart. See issue #22.
func EnsureCrioSocketSymlink() error {
	installer, err := NewCrioInstaller()
	if err != nil {
		return err
	}
	ci := installer.(*crioInstaller)
	if err := ci.fileManager.CreateDirectory(defaultCrioSocketDir, true); err != nil {
		return errorx.IllegalState.Wrap(err, "failed to create %s", defaultCrioSocketDir)
	}
	// The source is cri-o's unix socket, not a regular file or directory, so it
	// cannot go through fileManager.CreateSymbolicLink (which only accepts those
	// source types). A symlink's target type is irrelevant to link creation, so
	// create it directly — mirroring the drop-in's `ExecStartPost ... ln -sfn`.
	// Remove any stale link first so the create is idempotent. See issue #22.
	if err := os.Remove(defaultCrioSocketPath); err != nil && !os.IsNotExist(err) {
		return errorx.IllegalState.Wrap(err, "failed to remove existing %s", defaultCrioSocketPath)
	}
	if err := os.Symlink(getSandboxCrioSocketPath(), defaultCrioSocketPath); err != nil {
		return errorx.IllegalState.Wrap(err, "failed to create %s symlink", defaultCrioSocketPath)
	}
	return nil
}

// generateExpectedCrioSocketDropIn returns the systemd drop-in content that bridges
// cri-o's sandbox API socket to the default /var/run/crio/crio.sock path.
//
// Vendored cAdvisor (in kubelet) dials cri-o at a hardcoded /var/run/crio/crio.sock
// to discover the container image storage root and register the "crio-images"
// filesystem label. Because solo-weaver runs cri-o on a sandbox socket, that default
// path does not exist and the label is never registered, so kubelet's eviction
// manager logs `non-existent label "crio-images"` on every sync. This drop-in creates
// a symlink at the default path on every cri-o start (surviving the tmpfs /run wipe on
// reboot) and removes it on stop. See https://github.com/hashgraph/solo-weaver/issues/22.
func (ci *crioInstaller) generateExpectedCrioSocketDropIn() (string, error) {
	content, err := templates.Render(crioSocketDropInTemplate, struct{ SandboxSocket string }{
		SandboxSocket: getSandboxCrioSocketPath(),
	})
	if err != nil {
		return "", errorx.IllegalState.Wrap(err, "failed to render crio socket drop-in template")
	}

	return content, nil
}

// configureCrioSocketDropIn writes the crio.service drop-in that bridges the sandbox
// API socket to /var/run/crio/crio.sock (so cAdvisor can reach cri-o) and symlinks it
// into the host systemd drop-in directory. See issue #22.
func (ci *crioInstaller) configureCrioSocketDropIn() error {
	// Ensure the sandbox drop-in directory exists
	dropInDir := getCrioServiceDropInDir()
	if err := ci.fileManager.CreateDirectory(dropInDir, true); err != nil {
		return errorx.IllegalState.Wrap(err, "failed to create crio.service.d directory at %s", dropInDir)
	}

	// Write the drop-in file in the sandbox via the injected fileManager so the
	// write is atomic (temp-then-rename) — a systemd unit override must never be
	// observed partially written.
	dropInContent, err := ci.generateExpectedCrioSocketDropIn()
	if err != nil {
		return err
	}
	dropInPath := getCrioSocketDropInPath()
	if err := ci.fileManager.AtomicWriteFile(dropInPath, []byte(dropInContent), models.DefaultFilePerm); err != nil {
		if !errorx.IsOfType(err, fsx.FileSyncError) {
			return errorx.IllegalState.Wrap(err, "failed to write crio socket drop-in at %s", dropInPath)
		}
		// The drop-in is in place; only its directory sync failed. Configure's
		// callers treat any error as "not configured", so this only warns.
		logx.As().Warn().Err(err).Str("dir", dropInDir).
			Msgf("cri-o socket-bridge drop-in written but not synced to disk; check the disk (dmesg | tail), then run 'sudo sync %s'", dropInDir)
	}

	// Create the host drop-in directory and symlink the drop-in file into it
	systemDropInDir := getSystemCrioServiceDropInDir()
	if err := ci.fileManager.CreateDirectory(systemDropInDir, true); err != nil {
		return errorx.IllegalState.Wrap(err, "failed to create host crio.service.d directory at %s", systemDropInDir)
	}
	systemDropInPath := path.Join(systemDropInDir, CrioSocketDropInFile)
	if err := ci.fileManager.CreateSymbolicLink(dropInPath, systemDropInPath, true); err != nil {
		return errorx.IllegalState.Wrap(err, "failed to create crio socket drop-in symlink from %s to %s", dropInPath, systemDropInPath)
	}

	return nil
}

// updateCrioTomlConfig updates the CRI-O TOML configuration file with sandbox paths
func (ci *crioInstaller) updateCrioTomlConfig(confPath string) error {
	// Get expected configuration using shared logic
	expectedConfig := ci.generateExpectedCrioConfig()

	// Use TomlConfigManager to update the file
	return ci.tomlManager.UpdateTomlFile(confPath, expectedConfig)
}

// Generate crio-install list generates the crio-install list file
// This matches the shell command:
// touch ~/.crio-install
// cat <<EOF | tee ~/.crio-install
// $DESTDIR$OPT_CNI_BIN_DIR/*
// ...
// EOF
func (ci *crioInstaller) generateCrioInstallList(destDir string) error {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return errorx.IllegalState.Wrap(err, "failed to get user home directory")
	}
	installListPath := filepath.Join(homeDir, CrioInstallFile)

	// Generate the content using the shared logic
	content, err := ci.generateExpectedCrioInstallContent(destDir)
	if err != nil {
		return err
	}

	if err := os.WriteFile(installListPath, []byte(content), models.DefaultFilePerm); err != nil {
		return errorx.IllegalState.Wrap(err, "failed to write crio-install list file")
	}

	return nil
}

// Uninstall removes the CRI-O software from the sandbox and cleans up related files
// This reverses the operations performed by Install()
func (ci *crioInstaller) Uninstall() error {
	sandboxDir := models.Paths().SandboxDir

	// Remove all installed binaries
	binaries := []string{
		filepath.Join(sandboxDir, libexecCrioDir, "conmon"),
		filepath.Join(sandboxDir, libexecCrioDir, "conmonrs"),
		filepath.Join(sandboxDir, libexecCrioDir, "crun"),
		filepath.Join(sandboxDir, libexecCrioDir, "runc"),
		filepath.Join(sandboxDir, binDir, "crio"),
		filepath.Join(sandboxDir, binDir, "pinns"),
		filepath.Join(sandboxDir, binDir, "crictl"),
	}

	for _, binary := range binaries {
		err := ci.fileManager.RemoveAll(binary)
		if err != nil {
			return errorx.IllegalState.Wrap(err, "failed to remove CRI-O binary %s", binary)
		}
	}

	// Remove CNI plugins directory
	cniPluginsDir := filepath.Join(sandboxDir, optCniBinDir)
	err := ci.fileManager.RemoveAll(cniPluginsDir)
	if err != nil {
		return errorx.IllegalState.Wrap(err, "failed to remove CNI plugins directory %s", cniPluginsDir)
	}

	// Remove configuration files
	configFiles := []string{
		filepath.Join(sandboxDir, cniDir, CrioConfDisabledFile),
		filepath.Join(sandboxDir, etcDir, CrictlYamlFile),
		filepath.Join(sandboxDir, ociDir, CrioUmountConfFile),
		filepath.Join(sandboxDir, getSysconfigDir(), CrioDefaultConfigFile),
		filepath.Join(sandboxDir, etcCrioDir, PolicyJsonFile),
		filepath.Join(sandboxDir, crioConfdDir, CrioConfFile),
		filepath.Join(sandboxDir, man5Dir, CrioConf5File),
		filepath.Join(sandboxDir, man5Dir, CrioConfd5File),
		filepath.Join(sandboxDir, man8Dir, Crio8File),
		filepath.Join(sandboxDir, bashInstallDir, "crio"),
		filepath.Join(sandboxDir, fishInstallDir, CrioFishFile),
		filepath.Join(sandboxDir, zshInstallDir, "_crio"),
		filepath.Join(sandboxDir, userSystemdDir, CrioServiceFile),
		filepath.Join(sandboxDir, userSystemdDir, CrioServiceDropInDir, CrioSocketDropInFile),
		filepath.Join(sandboxDir, containersRegistriesConfdDir, RegistriesConfFile),
	}

	for _, config := range configFiles {
		err := ci.fileManager.RemoveAll(config)
		if err != nil {
			return errorx.IllegalState.Wrap(err, "failed to remove CRI-O config file %s", config)
		}
	}

	// Remove directories created during installation (only if empty)
	installDirs := []string{
		filepath.Join(sandboxDir, libexecCrioDir),
		filepath.Join(sandboxDir, bashInstallDir),
		filepath.Join(sandboxDir, fishInstallDir),
		filepath.Join(sandboxDir, zshInstallDir),
		filepath.Join(sandboxDir, containersRegistriesConfdDir),
		filepath.Join(sandboxDir, ociDir),
		filepath.Join(sandboxDir, crioConfdDir),
		filepath.Join(sandboxDir, man5Dir),
		filepath.Join(sandboxDir, man8Dir),
		filepath.Join(sandboxDir, userSystemdDir, CrioServiceDropInDir),
		filepath.Join(sandboxDir, userSystemdDir),
		filepath.Join(sandboxDir, cniDir),
	}

	for _, dir := range installDirs {
		err := ci.fileManager.RemoveAll(dir)
		if err != nil {
			return errorx.IllegalState.Wrap(err, "failed to remove CRI-O install directory %s", dir)
		}
	}

	// Remove .crio-install file
	homeDir, err := os.UserHomeDir()
	if err == nil {
		installListPath := filepath.Join(homeDir, CrioInstallFile)
		err := ci.fileManager.RemoveAll(installListPath)
		if err != nil {
			return errorx.IllegalState.Wrap(err, "failed to remove CRI-O install list file %s", installListPath)
		}
	}

	// Remove installed state
	_ = ci.clearInstalled()

	return nil
}

// RemoveConfiguration removes symlinks and restores the configuration files
// This reverses the operations performed by Configure()
func (ci *crioInstaller) RemoveConfiguration() error {
	sandboxDir := models.Paths().SandboxDir
	for _, name := range crioPathBinaries {
		_, err := ci.fileManager.RemoveSymbolicLinkIfTarget(filepath.Join(models.SystemBinDir, name), filepath.Join(sandboxDir, binDir, name))
		if err != nil {
			return errorx.IllegalState.Wrap(err, "failed to remove %s symlink", name)
		}
	}
	_, err := ci.fileManager.RemoveSymbolicLinkIfTarget(filepath.Join(etcDir, CrictlYamlFile), filepath.Join(sandboxDir, etcDir, CrictlYamlFile))
	if err != nil {
		return errorx.IllegalState.Wrap(err, "failed to remove /etc/%s symlink", CrictlYamlFile)
	}

	// Remove CRI-O service symlink
	systemdServicePath := filepath.Join(userSystemdDir, "crio.service")
	err = ci.fileManager.RemoveAll(systemdServicePath)
	if err != nil {
		return errorx.IllegalState.Wrap(err, "failed to remove CRI-O service symlink")
	}

	// Remove the cAdvisor socket-bridge drop-in directory (crio-exclusive) (issue #22)
	err = ci.fileManager.RemoveAll(getSystemCrioServiceDropInDir())
	if err != nil {
		return errorx.IllegalState.Wrap(err, "failed to remove CRI-O socket drop-in directory")
	}

	// Remove /etc/containers/registries.conf.d symlink
	err = ci.fileManager.RemoveAll(etcContainersFolder)
	if err != nil {
		return errorx.IllegalState.Wrap(err, "failed to remove CRI-O /etc/containers/registries.conf.d symlink")
	}

	// Remove /etc/default/crio configuration file from sandbox
	etcDefaultCrioPath := filepath.Join(sandboxDir, "etc", "default", CrioDefaultConfigFile)
	err = ci.fileManager.RemoveAll(etcDefaultCrioPath)
	if err != nil {
		return errorx.IllegalState.Wrap(err, "failed to remove /etc/default/crio configuration file")
	}

	// Remove configured state
	_ = ci.clearConfigured()

	return nil
}

// generateExpectedCrioInstallContent generates the expected content for .crio-install file
// This mirrors the logic in generateCrioInstallList() without writing to file
func (ci *crioInstaller) generateExpectedCrioInstallContent(destDir string) (string, error) {
	// Define relativePaths relative to destDir (same as in generateCrioInstallList())
	relativePaths := []string{
		filepath.Join(optCniBinDir, "*"),
		filepath.Join(cniDir, CrioConfDisabledFile),
		filepath.Join(libexecCrioDir, "conmon"),
		filepath.Join(libexecCrioDir, "conmonrs"),
		filepath.Join(libexecCrioDir, "crun"),
		filepath.Join(libexecCrioDir, "runc"),
		filepath.Join(binDir, "crio"),
		filepath.Join(binDir, "pinns"),
		filepath.Join(binDir, "crictl"),
		filepath.Join(etcDir, CrictlYamlFile),
		filepath.Join(ociDir, CrioUmountConfFile),
		filepath.Join(getSysconfigDir(), CrioDefaultConfigFile),
		filepath.Join(etcCrioDir, PolicyJsonFile),
		filepath.Join(crioConfdDir, CrioConfFile),
		filepath.Join(man5Dir, CrioConf5File),
		filepath.Join(man5Dir, CrioConfd5File),
		filepath.Join(man8Dir, Crio8File),
		filepath.Join(bashInstallDir, "crio"),
		filepath.Join(fishInstallDir, CrioFishFile),
		filepath.Join(zshInstallDir, "_crio"),
		filepath.Join(userSystemdDir, CrioServiceFile),
		filepath.Join(containersRegistriesConfdDir, RegistriesConfFile),
	}

	// Prepend destDir to each
	var fullPaths []string
	for _, p := range relativePaths {
		fullPaths = append(fullPaths, filepath.Join(destDir, p))
	}

	return strings.Join(fullPaths, "\n") + "\n", nil
}

// generateExpectedEtcDefaultCrioContent generates the expected content for /etc/default/crio file
// This mirrors the logic in generateEtcDefaultCrioConfigurationFile() without writing to file
func (ci *crioInstaller) generateExpectedEtcDefaultCrioContent() string {
	sandboxDir := models.Paths().SandboxDir

	return fmt.Sprintf(`# /etc/default/crio

# use "--enable-metrics" and "--metrics-port value"
#CRIO_METRICS_OPTIONS="--enable-metrics"

#CRIO_NETWORK_OPTIONS=
#CRIO_STORAGE_OPTIONS=

# CRI-O configuration directory
CRIO_CONFIG_OPTIONS="--config-dir=%s/etc/crio/crio.conf.d"
`, sandboxDir)
}

// generateExpectedCrioConfig returns the expected CRI-O TOML configuration
// with sandbox-specific paths.
//
// The configuration includes:
// - Runtime configuration: default runtime, container paths, runtime roots
// - API configuration: socket paths for CRI-O API communication
// - Storage configuration: container storage paths and version files
// - Network configuration: CNI network directories and plugin paths
// - NRI configuration: Node Resource Interface plugin paths and sockets
//
// All paths are adjusted to use the sandbox directory structure rather than
// system-wide paths, enabling isolated testing and development environments.
func (ci *crioInstaller) generateExpectedCrioConfig() map[string]interface{} {
	sandboxDir := models.Paths().SandboxDir
	sandboxLocalBin := models.Paths().SandboxLocalBinDir

	config := make(map[string]interface{})

	// Runtime configuration
	ci.tomlManager.SetNestedValue(config, "crio.runtime.default_runtime", "runc")
	ci.tomlManager.SetNestedValue(config, "crio.runtime.decryption_keys_path", filepath.Join(sandboxDir, "etc/crio/keys"))
	ci.tomlManager.SetNestedValue(config, "crio.runtime.container_exits_dir", filepath.Join(sandboxDir, "var/run/crio/exits"))
	ci.tomlManager.SetNestedValue(config, "crio.runtime.container_attach_socket_dir", filepath.Join(sandboxDir, "var/run/crio"))
	ci.tomlManager.SetNestedValue(config, "crio.runtime.namespaces_dir", filepath.Join(sandboxDir, "var/run"))
	ci.tomlManager.SetNestedValue(config, "crio.runtime.pinns_path", filepath.Join(sandboxLocalBin, "pinns"))
	ci.tomlManager.SetNestedValue(config, "crio.runtime.runtimes.runc.runtime_root", filepath.Join(sandboxDir, "run/runc"))

	// API configuration
	ci.tomlManager.SetNestedValue(config, "crio.api.listen", filepath.Join(sandboxDir, "var/run/crio/crio.sock"))

	// Storage configuration
	ci.tomlManager.SetNestedValue(config, "crio.root", filepath.Join(sandboxDir, "var/lib/containers/storage"))
	ci.tomlManager.SetNestedValue(config, "crio.runroot", filepath.Join(sandboxDir, "var/run/containers/storage"))
	ci.tomlManager.SetNestedValue(config, "crio.version_file", filepath.Join(sandboxDir, "var/run/crio/version"))
	ci.tomlManager.SetNestedValue(config, "crio.log_dir", filepath.Join(sandboxDir, "var/logs/crio/pods"))
	ci.tomlManager.SetNestedValue(config, "crio.clean_shutdown_file", filepath.Join(sandboxDir, "var/lib/crio/clean.shutdown"))

	// Network configuration
	ci.tomlManager.SetNestedValue(config, "crio.network.network_dir", filepath.Join(sandboxDir, "etc/cni/net.d"))
	ci.tomlManager.SetNestedValue(config, "crio.network.plugin_dirs", []interface{}{filepath.Join(sandboxDir, "opt/cni/bin")})

	// NRI configuration
	ci.tomlManager.SetNestedValue(config, "crio.nri.nri_plugin_dir", filepath.Join(sandboxDir, "opt/nri/plugins"))
	ci.tomlManager.SetNestedValue(config, "crio.nri.nri_plugin_config_dir", filepath.Join(sandboxDir, "etc/nri/conf.d"))
	ci.tomlManager.SetNestedValue(config, "crio.nri.nri_listen", filepath.Join(sandboxDir, "var/run/nri/nri.sock"))

	return config
}

func (ci *crioInstaller) verifySandboxBinaries() error {
	sandboxDir := models.Paths().SandboxDir

	requiredBinaries := []string{
		filepath.Join(sandboxDir, binDir, "crio"),
		filepath.Join(sandboxDir, binDir, "pinns"),
		filepath.Join(sandboxDir, binDir, "crictl"),
		filepath.Join(sandboxDir, libexecCrioDir, "conmon"),
		filepath.Join(sandboxDir, libexecCrioDir, "crun"),
		filepath.Join(sandboxDir, libexecCrioDir, "runc"),
	}

	for _, p := range requiredBinaries {
		_, exists, err := ci.fileManager.PathExists(p)
		if err != nil {
			return errorx.IllegalState.Wrap(err, "failed to check binary at %s", p)
		}
		if !exists {
			return NewFileNotFoundError(p)
		}
	}

	return nil
}

func (ci *crioInstaller) verifySandboxConfigs() (models.StringMap, error) {
	meta := models.NewStringMap()
	sandboxDir := models.Paths().SandboxDir

	requiredConfigs := map[string]string{
		CrioConfFile:          filepath.Join(sandboxDir, crioConfdDir, CrioConfFile),
		PolicyJsonFile:        filepath.Join(sandboxDir, etcCrioDir, PolicyJsonFile),
		RegistriesConfFile:    filepath.Join(sandboxDir, containersRegistriesConfdDir, RegistriesConfFile),
		CrioServiceFile:       filepath.Join(sandboxDir, userSystemdDir, CrioServiceFile),
		CrioSocketDropInFile:  getCrioSocketDropInPath(),
		CrioDefaultConfigFile: filepath.Join(sandboxDir, getSysconfigDir(), CrioDefaultConfigFile),
	}

	for k, p := range requiredConfigs {
		_, exists, err := ci.fileManager.PathExists(p)
		if err != nil {
			return nil, errorx.IllegalState.Wrap(err, "failed to check config file at %s", p)
		}
		if !exists {
			return nil, NewFileNotFoundError(p)
		}

		meta.Set(k, p)
	}

	// Verify systemd unit symlink: /usr/lib/systemd/system/crio.service -> <sandbox>/usr/lib/systemd/system/crio.service
	systemdPath := filepath.Join(userSystemdDir, CrioServiceFile)
	_, existsSysd, err := ci.fileManager.PathExists(systemdPath)
	if err != nil {
		return nil, errorx.IllegalState.Wrap(err, "failed to check system service file at %s", systemdPath)
	}
	if !existsSysd {
		return nil, NewFileNotFoundError(systemdPath)
	}
	fi, err := os.Lstat(systemdPath)
	if err != nil {
		return nil, errorx.IllegalState.Wrap(err, "failed to lstat %s", systemdPath)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		return nil, errorx.IllegalState.New("system service %s is not a symlink", systemdPath)
	}
	target, err := os.Readlink(systemdPath)
	if err != nil {
		return nil, errorx.IllegalState.Wrap(err, "failed to read symlink %s", systemdPath)
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(systemdPath), target)
	}
	target = filepath.Clean(target)
	expectedService := filepath.Clean(filepath.Join(sandboxDir, userSystemdDir, CrioServiceFile))
	if target != expectedService {
		return nil, errorx.IllegalState.New("system service symlink %s -> %s does not point to sandbox %s",
			systemdPath, target, expectedService)
	}
	meta.Set("crio.service.system", systemdPath)

	// Verify cAdvisor socket-bridge drop-in symlink: /usr/lib/systemd/system/crio.service.d/10-sandbox-socket.conf -> sandbox (issue #22)
	systemDropInPath := path.Join(getSystemCrioServiceDropInDir(), CrioSocketDropInFile)
	_, existsDropIn, err := ci.fileManager.PathExists(systemDropInPath)
	if err != nil {
		return nil, errorx.IllegalState.Wrap(err, "failed to check crio socket drop-in symlink at %s", systemDropInPath)
	}
	if !existsDropIn {
		return nil, NewFileNotFoundError(systemDropInPath)
	}
	fiDropIn, err := os.Lstat(systemDropInPath)
	if err != nil {
		return nil, errorx.IllegalState.Wrap(err, "failed to lstat %s", systemDropInPath)
	}
	if fiDropIn.Mode()&os.ModeSymlink == 0 {
		return nil, errorx.IllegalState.New("crio socket drop-in %s is not a symlink", systemDropInPath)
	}
	dropInTarget, err := os.Readlink(systemDropInPath)
	if err != nil {
		return nil, errorx.IllegalState.Wrap(err, "failed to read symlink %s", systemDropInPath)
	}
	if !filepath.IsAbs(dropInTarget) {
		dropInTarget = filepath.Join(filepath.Dir(systemDropInPath), dropInTarget)
	}
	dropInTarget = filepath.Clean(dropInTarget)
	expectedDropIn := filepath.Clean(getCrioSocketDropInPath())
	if dropInTarget != expectedDropIn {
		return nil, errorx.IllegalState.New("crio socket drop-in symlink %s -> %s does not point to sandbox %s",
			systemDropInPath, dropInTarget, expectedDropIn)
	}
	meta.Set("crio.socket.dropin.system", systemDropInPath)

	// Verify /etc/containers is symlinked to sandbox /etc/containers (so registries.conf.d is rooted in sandbox)
	systemContainersPath := etcContainersFolder // `/etc/containers`
	_, existsContainers, err := ci.fileManager.PathExists(systemContainersPath)
	if err != nil {
		return nil, errorx.IllegalState.Wrap(err, "failed to check system containers path at %s", systemContainersPath)
	}
	if !existsContainers {
		return nil, NewFileNotFoundError(systemContainersPath)
	}
	fi, err = os.Lstat(systemContainersPath)
	if err != nil {
		return nil, errorx.IllegalState.Wrap(err, "failed to lstat %s", systemContainersPath)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		return nil, errorx.IllegalState.New("system containers path %s is not a symlink", systemContainersPath)
	}
	target, err = os.Readlink(systemContainersPath)
	if err != nil {
		return nil, errorx.IllegalState.Wrap(err, "failed to read symlink %s", systemContainersPath)
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(systemContainersPath), target)
	}
	target = filepath.Clean(target)
	expectedContainers := filepath.Clean(filepath.Join(sandboxDir, etcContainersFolder))
	if target != expectedContainers {
		return nil, errorx.IllegalState.New("system containers symlink %s -> %s does not point to sandbox %s",
			systemContainersPath, target, expectedContainers)
	}
	meta.Set("containers.etc.system", systemContainersPath)

	return meta, nil
}
