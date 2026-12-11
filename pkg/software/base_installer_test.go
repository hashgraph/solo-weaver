// SPDX-License-Identifier: Apache-2.0

package software

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/hashgraph/solo-weaver/internal/state"
	"github.com/hashgraph/solo-weaver/internal/testutil"
	"github.com/hashgraph/solo-weaver/pkg/fsx"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	tmpFolder = "/opt/solo/weaver/tmp"
)

// TestScenario defines a test scenario with specific combinations of archives, binaries, and configs
type TestScenario struct {
	Name        string
	Archives    []ArchiveDetail
	Binaries    []BinaryDetail
	Configs     []ConfigDetail
	Files       map[string]string // Files to create in tar.gz archives
	Description string
}

// newTestInstallerWithScenario creates a test installer for a specific scenario
func newTestInstallerWithScenario(t *testing.T, scenario TestScenario) *baseInstaller {
	t.Helper()

	tempDir := t.TempDir()
	var tarGzChecksum string
	var filesChecksum map[string]string
	var err error

	// Create tar.gz if archives are defined
	if len(scenario.Archives) > 0 {
		tarGzPath := filepath.Join(tempDir, "test-artifact.tar.gz")
		tarGzChecksum, filesChecksum, err = testutil.CreateTestTarGz(tarGzPath, scenario.Files)
		require.NoError(t, err, "Failed to create test tar.gz")
	}

	// Setup mock HTTPS server for downloads (using TLS)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, ".tar.gz") && len(scenario.Archives) > 0:
			// Serve tar.gz archive
			tarGzPath := filepath.Join(tempDir, "test-artifact.tar.gz")
			fileContents, err := os.ReadFile(tarGzPath)
			require.NoError(t, err, "Failed to read test tar.gz")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(fileContents)
		case strings.Contains(r.URL.Path, "binary"):
			// Serve binary content
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("#!/bin/bash\necho 'test binary'\n"))
		case strings.Contains(r.URL.Path, "config"):
			// Serve config content
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("config_option=value\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	// Build archives with proper checksums
	archives := make([]ArchiveDetail, len(scenario.Archives))
	for i, archive := range scenario.Archives {
		archives[i] = ArchiveDetail{
			Name: archive.Name,
			URL:  server.URL + "/" + archive.Name,
			PlatformChecksum: PlatformChecksum{
				"test-os": {
					"test-arch": {
						Algorithm: "sha256",
						Value:     tarGzChecksum,
					},
				},
			},
		}
	}

	// Build binaries with proper checksums
	binaries := make([]BinaryDetail, len(scenario.Binaries))
	for i, binary := range scenario.Binaries {
		binaries[i] = BinaryDetail{
			Name:    binary.Name,
			URL:     binary.URL,
			Archive: binary.Archive,
		}

		// Set checksums based on binary source
		if binary.Archive != "" {
			// Binary from archive - use file checksum from tar.gz
			if filesChecksum != nil {
				binaries[i].PlatformChecksum = PlatformChecksum{
					"test-os": {
						"test-arch": {
							Algorithm: "sha256",
							Value:     filesChecksum[binary.Name],
						},
					},
				}
			}
		} else {
			// Binary from URL - calculate checksum of binary content
			binaryContent := "#!/bin/bash\necho 'test binary'\n"
			checksum := calculateSHA256([]byte(binaryContent))
			binaries[i].URL = server.URL + "/" + binary.Name
			binaries[i].PlatformChecksum = PlatformChecksum{
				"test-os": {
					"test-arch": {
						Algorithm: "sha256",
						Value:     checksum,
					},
				},
			}
		}
	}

	// Build configs with proper checksums
	configs := make([]ConfigDetail, len(scenario.Configs))
	for i, config := range scenario.Configs {
		configs[i] = ConfigDetail{
			Name:      config.Name,
			URL:       config.URL,
			Archive:   config.Archive,
			Algorithm: "sha256",
		}

		// Set checksums based on config source
		if config.Archive != "" {
			// Config from archive - use file checksum from tar.gz
			if filesChecksum != nil {
				configs[i].Value = filesChecksum[config.Name]
			}
		} else {
			// Config from URL - calculate checksum of config content
			configContent := "config_option=value\n"
			configs[i].URL = server.URL + "/" + config.Name
			configs[i].Value = calculateSHA256([]byte(configContent))
		}
	}

	fsxManager, err := fsx.NewManager()
	require.NoError(t, err)

	item := ArtifactMetadata{
		Name: "test-artifact",
		Versions: map[Version]VersionDetails{
			"1.0.0": {
				Archives: archives,
				Binaries: binaries,
				Configs:  configs,
			},
		},
	}

	// Create downloader with test server's HTTP client (trusts self-signed cert)
	client := server.Client()
	client.Timeout = 30 * time.Minute
	downloader := NewDownloader(WithHTTPClient(client))
	downloader.allowedDomains = []string{"localhost", "127.0.0.1"}

	bi := &baseInstaller{
		downloader:           downloader,
		software:             item.withPlatform("test-os", "test-arch"),
		fileManager:          fsxManager,
		versionToBeInstalled: "1.0.0",
	}

	// Match newBaseInstaller() defaults
	bi.verifyInstalled = bi.verifySandboxBinaries
	bi.verifyConfigured = bi.verifySandboxConfigs

	return bi
}

// calculateSHA256 calculates SHA256 checksum of given data
func calculateSHA256(data []byte) string {
	hash := sha256.New()
	hash.Write(data)
	return hex.EncodeToString(hash.Sum(nil))
}

func requireLinux(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only runs on Linux")
	}
}

func requireRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root privileges")
	}
}

// Test scenarios using table-driven tests
func Test_BaseInstaller_Scenarios(t *testing.T) {
	requireLinux(t)
	requireRoot(t)

	scenarios := []TestScenario{
		{
			Name:        "ArchivesOnly",
			Description: "Software distributed only as compressed archives",
			Archives: []ArchiveDetail{
				{Name: "test-artifact.tar.gz"},
			},
			Files: map[string]string{
				"README.md": "This is a test archive\n",
			},
		},
		{
			Name:        "BinariesOnlyByURL",
			Description: "Software distributed as direct binary downloads",
			Binaries: []BinaryDetail{
				{Name: "test-binary"},
			},
		},
		{
			Name:        "ConfigsOnlyByURL",
			Description: "Software distributed as direct config file downloads",
			Configs: []ConfigDetail{
				{Name: "test-config.conf"},
			},
		},
		{
			Name:        "ArchiveWithBinaries",
			Description: "Archive containing binary files",
			Archives: []ArchiveDetail{
				{Name: "test-artifact.tar.gz"},
			},
			Binaries: []BinaryDetail{
				{Name: "bin/test-binary", Archive: "test-artifact.tar.gz"},
			},
			Files: map[string]string{
				"bin/test-binary": "#!/bin/bash\necho 'test binary'\n",
			},
		},
		{
			Name:        "ArchiveWithConfigs",
			Description: "Archive containing configuration files",
			Archives: []ArchiveDetail{
				{Name: "test-artifact.tar.gz"},
			},
			Configs: []ConfigDetail{
				{Name: "config.conf", Archive: "test-artifact.tar.gz"},
			},
			Files: map[string]string{
				"config.conf": "config_option=value\n",
			},
		},
		{
			Name:        "ArchiveWithBinariesAndConfigs",
			Description: "Archive containing both binaries and config files",
			Archives: []ArchiveDetail{
				{Name: "test-artifact.tar.gz"},
			},
			Binaries: []BinaryDetail{
				{Name: "bin/test-binary", Archive: "test-artifact.tar.gz"},
			},
			Configs: []ConfigDetail{
				{Name: "config.conf", Archive: "test-artifact.tar.gz"},
			},
			Files: map[string]string{
				"bin/test-binary": "#!/bin/bash\necho 'test binary'\n",
				"config.conf":     "config_option=value\n",
			},
		},
		{
			Name:        "MultipleBinariesByURL",
			Description: "Multiple binaries downloaded directly",
			Binaries: []BinaryDetail{
				{Name: "binary1"},
				{Name: "binary2"},
			},
		},
		{
			Name:        "MultipleConfigs",
			Description: "Multiple config files downloaded directly",
			Configs: []ConfigDetail{
				{Name: "config1.conf"},
				{Name: "config2.conf"},
			},
		},
		{
			Name:        "MixedSources",
			Description: "Mixed scenario with archive, direct binary, and direct config",
			Archives: []ArchiveDetail{
				{Name: "test-artifact.tar.gz"},
			},
			Binaries: []BinaryDetail{
				{Name: "bin/archive-binary", Archive: "test-artifact.tar.gz"},
				{Name: "direct-binary"},
			},
			Configs: []ConfigDetail{
				{Name: "archive-config.conf", Archive: "test-artifact.tar.gz"},
				{Name: "direct-config.conf"},
			},
			Files: map[string]string{
				"bin/archive-binary":  "#!/bin/bash\necho 'archive binary'\n",
				"archive-config.conf": "archive_config=value\n",
			},
		},
		{
			Name:        "MultipleArchives",
			Description: "Multiple archives with different contents",
			Archives: []ArchiveDetail{
				{Name: "binaries.tar.gz"},
				{Name: "configs.tar.gz"},
			},
			Binaries: []BinaryDetail{
				{Name: "bin/binary1", Archive: "binaries.tar.gz"},
				{Name: "bin/binary2", Archive: "binaries.tar.gz"},
			},
			Configs: []ConfigDetail{
				{Name: "config1.conf", Archive: "configs.tar.gz"},
				{Name: "config2.conf", Archive: "configs.tar.gz"},
			},
			Files: map[string]string{
				"bin/binary1":  "#!/bin/bash\necho 'binary1'\n",
				"bin/binary2":  "#!/bin/bash\necho 'binary2'\n",
				"config1.conf": "config1=value\n",
				"config2.conf": "config2=value\n",
			},
		},
	}

	for _, scenario := range scenarios {
		t.Run(scenario.Name, func(t *testing.T) {
			// Test Download
			t.Run("Download", func(t *testing.T) {
				testutil.ResetTestEnvironment(t)
				installer := newTestInstallerWithScenario(t, scenario)
				err := installer.Download()
				require.NoError(t, err, "Download should succeed for scenario: %s", scenario.Description)

				// Verify downloaded files exist
				downloadFolder := models.Paths().DownloadsDir

				// Check archives
				for _, archive := range scenario.Archives {
					archivePath := path.Join(downloadFolder, archive.Name)
					_, err := os.Stat(archivePath)
					require.NoError(t, err, "Archive %s should exist", archive.Name)
				}

				// Check directly downloaded binaries
				for _, binary := range scenario.Binaries {
					if binary.Archive == "" { // Only check direct downloads
						binaryPath := path.Join(downloadFolder, binary.Name)
						_, err := os.Stat(binaryPath)
						require.NoError(t, err, "Binary %s should exist", binary.Name)
					}
				}

				// Check directly downloaded configs
				for _, config := range scenario.Configs {
					if config.Archive == "" { // Only check direct downloads
						configPath := path.Join(downloadFolder, config.Name)
						_, err := os.Stat(configPath)
						require.NoError(t, err, "Config %s should exist", config.Name)
					}
				}
			})

			// Test Extract (only if archives exist)
			if len(scenario.Archives) > 0 {
				t.Run("Extract", func(t *testing.T) {
					testutil.ResetTestEnvironment(t)
					installer := newTestInstallerWithScenario(t, scenario)

					// Download first
					err := installer.Download()
					require.NoError(t, err, "Download should succeed")

					// Then extract
					err = installer.Extract()
					require.NoError(t, err, "Extract should succeed for scenario: %s", scenario.Description)

					// Verify extracted files exist
					extractFolder := installer.extractFolder()

					// There should be files extracted from archives
					extractedFiles, err := os.ReadDir(extractFolder)
					require.NoError(t, err)
					require.Greater(t, len(extractedFiles), 0, "Extraction directory should contain files")

					// Check extracted binaries
					for _, binary := range scenario.Binaries {
						if binary.Archive != "" {
							binaryPath := path.Join(extractFolder, binary.Name)
							_, err := os.Stat(binaryPath)
							require.NoError(t, err, "Extracted binary %s should exist", binary.Name)
						}
					}

					// Check extracted configs
					for _, config := range scenario.Configs {
						if config.Archive != "" {
							configPath := path.Join(extractFolder, config.Name)
							_, err := os.Stat(configPath)
							require.NoError(t, err, "Extracted config %s should exist", config.Name)
						}
					}
				})
			}

			// Test Install (only if binaries exist)
			if len(scenario.Binaries) > 0 {
				t.Run("Install", func(t *testing.T) {
					testutil.ResetTestEnvironment(t)
					installer := newTestInstallerWithScenario(t, scenario)

					// Download and extract first
					err := installer.Download()
					require.NoError(t, err, "Download should succeed")

					if len(scenario.Archives) > 0 {
						err = installer.Extract()
						require.NoError(t, err, "Extract should succeed")
					}

					// Then install
					err = installer.Install()
					require.NoError(t, err, "Install should succeed for scenario: %s", scenario.Description)

					// Verify installed binaries exist in sandbox
					sandboxBinDir := models.Paths().SandboxBinDir
					for _, binary := range scenario.Binaries {
						binaryBasename := path.Base(binary.Name)
						sandboxBinary := path.Join(sandboxBinDir, binaryBasename)
						_, err := os.Stat(sandboxBinary)
						require.NoError(t, err, "Installed binary %s should exist in sandbox", binaryBasename)
					}
				})
			}

			// Test Configure and IsConfigured (only if binaries exist)
			if len(scenario.Binaries) > 0 {
				t.Run("Configure", func(t *testing.T) {
					testutil.ResetTestEnvironment(t)
					installer := newTestInstallerWithScenario(t, scenario)

					// Download, extract, and install first
					err := installer.Download()
					require.NoError(t, err, "Download should succeed")

					if len(scenario.Archives) > 0 {
						err = installer.Extract()
						require.NoError(t, err, "Extract should succeed")
					}

					err = installer.Install()
					require.NoError(t, err, "Install should succeed")

					// Then configure
					err = installer.Configure()
					require.NoError(t, err, "Configure should succeed for scenario: %s", scenario.Description)

					// Verify symbolic links exist
					for _, binary := range scenario.Binaries {
						binaryBasename := path.Base(binary.Name)
						systemBinary := path.Join(models.SystemBinDir, binaryBasename)
						_, err := os.Lstat(systemBinary)
						require.NoError(t, err, "Symbolic link %s should exist", systemBinary)
					}
				})

				// Test Cleanup
				t.Run("Cleanup", func(t *testing.T) {
					testutil.ResetTestEnvironment(t)
					installer := newTestInstallerWithScenario(t, scenario)

					// Download and extract first
					err := installer.Download()
					require.NoError(t, err, "Download should succeed")

					if len(scenario.Archives) > 0 {
						err = installer.Extract()
						require.NoError(t, err, "Extract should succeed")
					}

					// Install binaries if they exist
					if len(scenario.Binaries) > 0 {
						err = installer.Install()
						require.NoError(t, err, "Install should succeed")
					}

					// Then cleanup
					err = installer.Cleanup()
					require.NoError(t, err, "Cleanup should succeed for scenario: %s", scenario.Description)

					// Verify software-specific extraction folder was removed
					softwareFolder := path.Join(models.Paths().TempDir, installer.software.Name)
					_, err = os.Stat(softwareFolder)
					require.True(t, os.IsNotExist(err), "Software-specific folder should be removed after cleanup")

					// Verify shared downloads folder still exists (not removed)
					downloadFolder := models.Paths().DownloadsDir
					_, err = os.Stat(downloadFolder)
					require.NoError(t, err, "Shared downloads folder should be preserved after cleanup")
				})

			}
		})
	}
}

// Legacy tests - keeping existing test structure for compatibility
func newTestInstaller(t *testing.T) *baseInstaller {
	t.Helper()

	// TempDir auto-cleans at the end of the test
	tempDir := t.TempDir()

	// Build the tar.gz used by the server
	tarGzPath := filepath.Join(tempDir, "test-artifact.tar.gz")
	checksum, filesChecksum, err := testutil.CreateTestTarGz(tarGzPath, nil)
	require.NoError(t, err, "Failed to create test tar.gz")

	fileContents, err := os.ReadFile(tarGzPath)
	require.NoError(t, err, "Failed to read test tar.gz")

	// Keep server alive for the duration of the test (using TLS for HTTPS)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(fileContents)
	}))
	t.Cleanup(server.Close)

	fsxManager, err := fsx.NewManager()
	require.NoError(t, err)
	item := ArtifactMetadata{
		Name: "test-artifact",
		Versions: map[Version]VersionDetails{
			"1.0.0": {
				Archives: []ArchiveDetail{
					{
						Name: "test-artifact.tar.gz",
						URL:  server.URL + "/test-artifact.tar.gz",
						PlatformChecksum: PlatformChecksum{
							"test-os": {
								"test-arch": {
									Algorithm: "sha256",
									Value:     checksum,
								},
							},
						},
					},
				},
				Binaries: []BinaryDetail{
					{
						Name:    "bin/test-binary",
						Archive: "test-artifact.tar.gz",
						PlatformChecksum: PlatformChecksum{
							"test-os": {
								"test-arch": {
									Algorithm: "sha256",
									Value:     filesChecksum["bin/test-binary"],
								},
							},
						},
					},
				},
				Configs: []ConfigDetail{
					{
						Name:      "config.conf",
						Archive:   "test-artifact.tar.gz",
						Algorithm: "sha256",
						Value:     filesChecksum["config.conf"],
					},
				},
			},
		},
	}

	// Create downloader with test server's HTTP client (trusts self-signed cert)
	client := server.Client()
	client.Timeout = 30 * time.Minute
	downloader := NewDownloader(WithHTTPClient(client), WithAllowedDomains([]string{"localhost", "127.0.0.1"}))

	return &baseInstaller{
		downloader:           downloader,
		software:             item.withPlatform("test-os", "test-arch"),
		fileManager:          fsxManager,
		versionToBeInstalled: "1.0.0",
	}
}

// Test successful download
func Test_BaseInstaller_Download_Success(t *testing.T) {
	testutil.ResetTestEnvironment(t)

	//
	// Given
	//
	installer := newTestInstaller(t)

	//
	// When
	//
	err := installer.Download()

	//
	// Then
	//
	require.NoError(t, err, "Failed to download test-artifact")
}

// Test when download fails due to invalid configuration
func Test_BaseInstaller_Download_Fails(t *testing.T) {
	testutil.ResetTestEnvironment(t)

	//
	// Given
	//
	installer := newTestInstaller(t)
	installer.versionToBeInstalled = "invalidversion" // Set to a version that doesn't exist

	//
	// When
	//
	err := installer.Download()

	//
	// Then
	//
	require.Error(t, err, "Download should fail")
	require.True(t, errorx.IsOfType(err, VersionNotFoundError), "Error should be of type VersionNotFoundError")
}

// Test when checksum fails (this test might need adjustment based on actual config)
func Test_BaseInstaller_Download_ChecksumFails(t *testing.T) {
	testutil.ResetTestEnvironment(t)

	//
	// Given
	installer := newTestInstaller(t)

	// Corrupt the checksum - update the first binary's checksum for the test platform
	vd := installer.software.Versions["1.0.0"]
	require.Len(t, vd.Archives, 1, "There should be at least one archive in version details")

	// Get the first binary and update its checksum
	archive := vd.Archives[0]
	if platformChecksums, ok := archive.PlatformChecksum["test-os"]; ok {
		if checksum, ok := platformChecksums["test-arch"]; ok {
			checksum.Value = "invalidchecksum"
			platformChecksums["test-arch"] = checksum
			archive.PlatformChecksum["test-os"] = platformChecksums
			vd.Archives[0] = archive
			installer.software.Versions["1.0.0"] = vd
		}
	}

	//
	// When
	//
	err := installer.Download()

	//
	// Then
	//
	require.Error(t, err, "Download should fail")
	require.True(t, errorx.IsOfType(err, ChecksumError), "Error should be of type ChecksumError")

}

// Test idempotency with existing valid file
func Test_BaseInstaller_Download_Idempotency_ExistingFile(t *testing.T) {
	testutil.ResetTestEnvironment(t)

	//
	// Given
	//
	installer := newTestInstaller(t)

	err := installer.Download()
	require.NoError(t, err, "Failed to download test-artifact")

	//
	// When
	//

	// Trigger Download again
	err = installer.Download()

	//
	// Then
	//
	require.NoError(t, err, "Download should succeed again due to idempotency")
}

func Test_BaseInstaller_Download_Idempotency_ExistingFile_WrongChecksum(t *testing.T) {
	testutil.ResetTestEnvironment(t)

	//
	// Given
	//
	installer := newTestInstaller(t)

	// create empty file to emulate first download with wrong checksum
	err := os.MkdirAll(models.Paths().DownloadsDir, models.DefaultDirOrExecPerm)
	require.NoError(t, err, "Failed to create download folder")

	destinationFile := path.Join(models.Paths().DownloadsDir, "test-artifact.tar.gz")

	err = os.WriteFile(destinationFile, []byte(""), models.DefaultDirOrExecPerm)
	require.NoError(t, err, "Failed to create empty file")

	//
	// When
	//
	err = installer.Download()

	//
	// Then
	//
	require.NoError(t, err, "Download should succeed again due to idempotency")
	// Check that the file exists
	_, err = os.Stat(destinationFile)
	require.NoError(t, err, "File should exist after download")
}

func Test_BaseInstaller_Extract_Success(t *testing.T) {
	testutil.ResetTestEnvironment(t)

	//
	// Given
	//
	installer := newTestInstaller(t)

	//
	// When
	//
	err := installer.Download()
	require.NoError(t, err, "Failed to download test-artifact")

	err = installer.Extract()

	//
	// Then
	//
	require.NoError(t, err, "Failed to extract test-artifact")
	// validate there are multiple files under extracted folder
	extractedFolder := tmpFolder + "/test-artifact/unpack"
	files, err := os.ReadDir(extractedFolder)
	require.NoError(t, err, "Failed to read extracted folder")
	require.Greater(t, len(files), 0, "No files found in extracted folder")
}

func Test_BaseInstaller_Extract_Error(t *testing.T) {
	testutil.ResetTestEnvironment(t)

	//
	// Given
	//

	// Create a regular file where the directory should be created
	conflictingFile := tmpFolder + "/test-artifact/unpack"
	err := os.MkdirAll(tmpFolder+"/test-artifact", models.DefaultDirOrExecPerm)
	require.NoError(t, err, "Failed to create cri-o directory")
	err = os.WriteFile(conflictingFile, []byte("blocking file"), models.DefaultFilePerm)
	require.NoError(t, err, "Failed to create blocking file")

	// Override cleanup to remove the file we created
	t.Cleanup(func() {
		_ = os.Remove(conflictingFile)
	})

	//
	// When
	//
	installer := newTestInstaller(t)

	err = installer.Download()
	require.NoError(t, err, "Failed to download test-artifact")

	err = installer.Extract()

	//
	// Then
	//
	require.Error(t, err, "Extract should fail due to permission error")
	require.True(t, errorx.IsOfType(err, ExtractionError), "Error should be of type ExtractError")
}

func Test_BaseInstaller_replaceAllInFile(t *testing.T) {
	//
	// Given
	//
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockFsx := fsx.NewMockManager(ctrl)

	origContent := "ExecStart=/usr/bin/kubelet $KUBELET_KUBEADM_ARGS\n"
	expectedContent := "ExecStart=/custom/bin/kubelet $KUBELET_KUBEADM_ARGS\n"
	filePath := "/tmp/test-10-kubeadm.conf"

	mockFsx.EXPECT().ReadFile(filePath, int64(-1)).Return([]byte(origContent), nil)
	mockFsx.EXPECT().WriteFile(filePath, []byte(expectedContent)).Return(nil)
	mockFsx.EXPECT().WritePermissions(filePath, gomock.Any(), false).Return(nil)

	ki := kubeadmInstaller{
		baseInstaller: &baseInstaller{
			fileManager: mockFsx,
		},
	}

	//
	// When
	//
	newKubeletPath := "/custom/bin/kubelet"
	err := ki.replaceAllInFile(filePath, "/usr/bin/kubelet", newKubeletPath)
	require.NoError(t, err, "failed to replace kubelet path in file")
}

func Test_BaseInstaller_Uninstall_Success(t *testing.T) {
	testutil.ResetTestEnvironment(t)

	//
	// Given
	//

	// Create a test installer with actual file manager
	fsxManager, err := fsx.NewManager()
	require.NoError(t, err)

	software := &ArtifactMetadata{
		Name: "test-software",
		Versions: map[Version]VersionDetails{
			"1.0.0": {
				Binaries: []BinaryDetail{
					{Name: "test-binary"},
				},
			},
		},
	}

	installer := &baseInstaller{
		software:             software,
		versionToBeInstalled: "1.0.0",
		fileManager:          fsxManager,
	}

	// Create sandbox directory structure
	sandboxBinDir := models.Paths().SandboxBinDir
	err = os.MkdirAll(sandboxBinDir, models.DefaultDirOrExecPerm)
	require.NoError(t, err)

	sandboxBinary := path.Join(sandboxBinDir, "test-binary")
	err = os.WriteFile(sandboxBinary, []byte("#!/bin/bash\necho 'test'\n"), models.DefaultDirOrExecPerm)
	require.NoError(t, err)

	// Create symlink in system bin directory
	systemBinary := path.Join(models.SystemBinDir, "test-binary")
	err = os.Symlink(sandboxBinary, systemBinary)
	require.NoError(t, err)

	// Verify everything exists before uninstall
	_, err = os.Lstat(systemBinary)
	require.NoError(t, err, "Symlink should exist before uninstall")
	_, err = os.Stat(sandboxBinary)
	require.NoError(t, err, "Sandbox binary should exist before uninstall")

	//
	// When
	//

	// Execute uninstall
	err = installer.Uninstall()
	require.NoError(t, err)

	//
	// Then
	//

	// Verify only sandbox binary is removed, symlink should remain
	_, err = os.Lstat(systemBinary)
	require.NoError(t, err, "Symlink should still exist after uninstall (not removed by Uninstall)")
	_, err = os.Stat(sandboxBinary)
	require.True(t, os.IsNotExist(err), "Sandbox binary should be removed after uninstall")

	// Clean up the symlink we created
	t.Cleanup(func() {
		_ = os.Remove(systemBinary)
	})
}

func Test_BaseInstaller_Uninstall_PermissionError(t *testing.T) {
	testutil.RequireChattrSupport(t)
	testutil.ResetTestEnvironment(t)

	//
	// Given
	//

	// Create a test installer with actual file manager
	fsxManager, err := fsx.NewManager()
	require.NoError(t, err)

	software := &ArtifactMetadata{
		Name: "test-software",
		Versions: map[Version]VersionDetails{
			"1.0.0": {
				Binaries: []BinaryDetail{
					{Name: "test-binary"},
				},
			},
		},
	}

	installer := &baseInstaller{
		software:             software,
		versionToBeInstalled: "1.0.0",
		fileManager:          fsxManager,
	}

	// Create sandbox directory structure
	sandboxBinDir := models.Paths().SandboxBinDir
	err = os.MkdirAll(sandboxBinDir, models.DefaultDirOrExecPerm)
	require.NoError(t, err)

	sandboxBinary := path.Join(sandboxBinDir, "test-binary")
	err = os.WriteFile(sandboxBinary, []byte("#!/bin/bash\necho 'test'\n"), models.DefaultDirOrExecPerm)
	require.NoError(t, err)

	// Make the sandbox bin directory read-only
	cmd := exec.Command("chattr", "+i", sandboxBinDir)
	err = cmd.Run()
	require.NoError(t, err, "Failed to make sandbox bin directory read-only")

	// Restore permissions after test
	t.Cleanup(func() {
		_ = exec.Command("chattr", "-i", sandboxBinDir).Run()
		_ = os.Remove(sandboxBinary)
	})

	//
	// When
	//

	// Execute uninstall - should fail due to read-only directory
	err = installer.Uninstall()

	//
	// Then
	//
	require.Error(t, err)
	require.True(t, errorx.IsOfType(err, UninstallationError))

}

func Test_BaseInstaller_Uninstall_NoDownloadFolder(t *testing.T) {
	testutil.ResetTestEnvironment(t)

	//
	// Given
	//

	// Create a test installer with actual file manager
	fsxManager, err := fsx.NewManager()
	require.NoError(t, err)

	software := &ArtifactMetadata{
		Name: "test-software",
		Versions: map[Version]VersionDetails{
			"1.0.0": {
				Binaries: []BinaryDetail{
					{Name: "test-binary"},
				},
			},
		},
	}

	installer := &baseInstaller{
		software:             software,
		versionToBeInstalled: "1.0.0",
		fileManager:          fsxManager,
	}

	// Create sandbox bin directory with a binary
	sandboxBinDir := models.Paths().SandboxBinDir
	err = os.MkdirAll(sandboxBinDir, models.DefaultDirOrExecPerm)
	require.NoError(t, err)

	sandboxBinary := path.Join(sandboxBinDir, "test-binary")
	err = os.WriteFile(sandboxBinary, []byte("#!/bin/bash\necho 'test'\n"), models.DefaultDirOrExecPerm)
	require.NoError(t, err)

	// Don't create download folder - it shouldn't exist

	// Verify sandbox binary exists but download folder doesn't
	_, err = os.Stat(sandboxBinary)
	require.NoError(t, err, "Sandbox binary should exist")

	downloadFolder := path.Join(models.Paths().TempDir, "test-software")
	_, err = os.Stat(downloadFolder)
	require.True(t, os.IsNotExist(err), "Download folder should not exist")

	//
	// When
	//

	// Execute uninstall - should succeed even without download folder
	err = installer.Uninstall()

	//
	// Then
	//
	require.NoError(t, err)

	// Verify sandbox binary is cleaned up
	_, err = os.Stat(sandboxBinary)
	require.True(t, os.IsNotExist(err), "Sandbox binary should be removed after uninstall")
}

func Test_BaseInstaller_Uninstall_VersionNotFound(t *testing.T) {
	testutil.ResetTestEnvironment(t)

	//
	// Given
	//

	// Create a test installer with actual file manager
	fsxManager, err := fsx.NewManager()
	require.NoError(t, err)

	software := &ArtifactMetadata{
		Name: "test-software",
		Versions: map[Version]VersionDetails{
			"1.0.0": {
				Binaries: []BinaryDetail{
					{Name: "test-binary"},
				},
			},
		},
	}

	installer := &baseInstaller{
		software:             software,
		versionToBeInstalled: "2.0.0", // Version not in metadata
		fileManager:          fsxManager,
	}

	//
	// When
	//

	// Execute uninstall with non-existent version
	err = installer.Uninstall()

	//
	// Then
	//
	require.Error(t, err)
	require.True(t, errorx.IsOfType(err, UninstallationError))
}

func Test_BaseInstaller_Uninstall_MultipleBinaries(t *testing.T) {
	testutil.ResetTestEnvironment(t)

	//
	// Given
	//

	// Create a test installer with actual file manager
	fsxManager, err := fsx.NewManager()
	require.NoError(t, err)

	software := &ArtifactMetadata{
		Name: "test-software",
		Versions: map[Version]VersionDetails{
			"1.0.0": {
				Binaries: []BinaryDetail{
					{Name: "binary1"},
					{Name: "binary2"},
					{Name: "subdir/binary3"},
				},
			},
		},
	}

	installer := &baseInstaller{
		software:             software,
		versionToBeInstalled: "1.0.0",
		fileManager:          fsxManager,
	}

	// Create sandbox directory structure
	sandboxBinDir := models.Paths().SandboxBinDir
	err = os.MkdirAll(sandboxBinDir, models.DefaultDirOrExecPerm)
	require.NoError(t, err)

	// Create binaries in sandbox
	sandboxBinary1 := path.Join(sandboxBinDir, "binary1")
	err = os.WriteFile(sandboxBinary1, []byte("#!/bin/bash\necho 'binary1'\n"), models.DefaultDirOrExecPerm)
	require.NoError(t, err)

	sandboxBinary2 := path.Join(sandboxBinDir, "binary2")
	err = os.WriteFile(sandboxBinary2, []byte("#!/bin/bash\necho 'binary2'\n"), models.DefaultDirOrExecPerm)
	require.NoError(t, err)

	sandboxBinary3 := path.Join(sandboxBinDir, "binary3")
	err = os.WriteFile(sandboxBinary3, []byte("#!/bin/bash\necho 'binary3'\n"), models.DefaultDirOrExecPerm)
	require.NoError(t, err)

	// Create symlinks for all binaries
	systemBinary1 := path.Join(models.SystemBinDir, "binary1")
	err = os.Symlink(sandboxBinary1, systemBinary1)
	require.NoError(t, err)

	systemBinary2 := path.Join(models.SystemBinDir, "binary2")
	err = os.Symlink(sandboxBinary2, systemBinary2)
	require.NoError(t, err)

	systemBinary3 := path.Join(models.SystemBinDir, "binary3")
	err = os.Symlink(sandboxBinary3, systemBinary3)
	require.NoError(t, err)

	//
	// When
	//

	// Execute uninstall
	err = installer.Uninstall()

	//
	// Then
	//
	require.NoError(t, err)

	// Verify symlinks still exist (not removed by Uninstall)
	_, err = os.Lstat(systemBinary1)
	require.NoError(t, err, "Symlink for binary1 should still exist after uninstall")
	_, err = os.Lstat(systemBinary2)
	require.NoError(t, err, "Symlink for binary2 should still exist after uninstall")
	_, err = os.Lstat(systemBinary3)
	require.NoError(t, err, "Symlink for binary3 should still exist after uninstall")

	// Verify all sandbox binaries are removed
	_, err = os.Stat(sandboxBinary1)
	require.True(t, os.IsNotExist(err), "Sandbox binary1 should be removed")
	_, err = os.Stat(sandboxBinary2)
	require.True(t, os.IsNotExist(err), "Sandbox binary2 should be removed")
	_, err = os.Stat(sandboxBinary3)
	require.True(t, os.IsNotExist(err), "Sandbox binary3 should be removed")

	// Clean up the symlinks we created
	t.Cleanup(func() {
		_ = os.Remove(systemBinary1)
		_ = os.Remove(systemBinary2)
		_ = os.Remove(systemBinary3)
	})
}

func Test_BaseInstaller_Uninstall_SymlinkPointsToOurBinary(t *testing.T) {
	testutil.ResetTestEnvironment(t)

	//
	// Given
	//

	// Create a test installer with actual file manager
	fsxManager, err := fsx.NewManager()
	require.NoError(t, err)

	software := &ArtifactMetadata{
		Name: "test-software",
		Versions: map[Version]VersionDetails{
			"1.0.0": {
				Binaries: []BinaryDetail{
					{Name: "test-binary"},
				},
			},
		},
	}

	installer := &baseInstaller{
		software:             software,
		versionToBeInstalled: "1.0.0",
		fileManager:          fsxManager,
	}

	// Create sandbox directory structure
	sandboxBinDir := models.Paths().SandboxBinDir
	err = os.MkdirAll(sandboxBinDir, models.DefaultDirOrExecPerm)
	require.NoError(t, err)

	sandboxBinary := path.Join(sandboxBinDir, "test-binary")
	err = os.WriteFile(sandboxBinary, []byte("#!/bin/bash\necho 'test'\n"), models.DefaultDirOrExecPerm)
	require.NoError(t, err)

	// Create symlink that points to our sandbox binary
	systemBinary := path.Join(models.SystemBinDir, "test-binary")
	err = os.Symlink(sandboxBinary, systemBinary)
	require.NoError(t, err)

	// Verify symlink points to our binary
	linkTarget, err := os.Readlink(systemBinary)
	require.NoError(t, err)
	require.Equal(t, sandboxBinary, linkTarget)

	//
	// When
	//

	// Execute uninstall
	err = installer.Uninstall()

	//
	// Then
	//
	require.NoError(t, err)

	// Verify symlink still exists (not removed by Uninstall)
	_, err = os.Lstat(systemBinary)
	require.NoError(t, err, "Symlink should still exist after uninstall (not removed by Uninstall)")

	// Verify sandbox binary is removed
	_, err = os.Stat(sandboxBinary)
	require.True(t, os.IsNotExist(err), "Sandbox binary should be removed after uninstall")

	// Clean up the symlink we created
	t.Cleanup(func() {
		_ = os.Remove(systemBinary)
	})
}

// Tests for RemoveConfiguration method
func Test_BaseInstaller_RestoreConfiguration_Success(t *testing.T) {
	testutil.ResetTestEnvironment(t)

	//
	// Given
	//

	// Create a test installer with actual file manager
	fsxManager, err := fsx.NewManager()
	require.NoError(t, err)

	software := &ArtifactMetadata{
		Name: "test-software",
		Versions: map[Version]VersionDetails{
			"1.0.0": {
				Binaries: []BinaryDetail{
					{Name: "test-binary"},
				},
			},
		},
	}

	installer := &baseInstaller{
		software:             software,
		versionToBeInstalled: "1.0.0",
		fileManager:          fsxManager,
	}

	// Create sandbox directory structure
	sandboxBinDir := models.Paths().SandboxBinDir
	err = os.MkdirAll(sandboxBinDir, models.DefaultDirOrExecPerm)
	require.NoError(t, err)

	sandboxBinary := path.Join(sandboxBinDir, "test-binary")
	err = os.WriteFile(sandboxBinary, []byte("#!/bin/bash\necho 'test'\n"), models.DefaultDirOrExecPerm)
	require.NoError(t, err)

	// Create symlink in system bin directory that points to our sandbox binary
	systemBinary := path.Join(models.SystemBinDir, "test-binary")
	err = os.Symlink(sandboxBinary, systemBinary)
	require.NoError(t, err)

	// Verify symlink exists and points to our binary before RemoveConfiguration
	_, err = os.Lstat(systemBinary)
	require.NoError(t, err, "Symlink should exist before RemoveConfiguration")
	linkTarget, err := os.Readlink(systemBinary)
	require.NoError(t, err)
	require.Equal(t, sandboxBinary, linkTarget)

	//
	// When
	//

	// Execute RemoveConfiguration
	err = installer.RemoveConfiguration()
	require.NoError(t, err)

	//
	// Then
	//

	// Verify symlink is removed
	_, err = os.Lstat(systemBinary)
	require.True(t, os.IsNotExist(err), "Symlink should be removed after RemoveConfiguration")

	// Verify sandbox binary still exists (RemoveConfiguration doesn't remove it)
	_, err = os.Stat(sandboxBinary)
	require.NoError(t, err, "Sandbox binary should still exist after RemoveConfiguration")
}

func Test_BaseInstaller_RestoreConfiguration_SymlinkPointsToOtherBinary(t *testing.T) {
	testutil.ResetTestEnvironment(t)

	//
	// Given
	//

	// Create a test installer with actual file manager
	fsxManager, err := fsx.NewManager()
	require.NoError(t, err)

	software := &ArtifactMetadata{
		Name: "test-software",
		Versions: map[Version]VersionDetails{
			"1.0.0": {
				Binaries: []BinaryDetail{
					{Name: "test-binary"},
				},
			},
		},
	}

	installer := &baseInstaller{
		software:             software,
		versionToBeInstalled: "1.0.0",
		fileManager:          fsxManager,
	}

	// Create sandbox directory structure
	sandboxBinDir := models.Paths().SandboxBinDir
	err = os.MkdirAll(sandboxBinDir, models.DefaultDirOrExecPerm)
	require.NoError(t, err)

	sandboxBinary := path.Join(sandboxBinDir, "test-binary")
	err = os.WriteFile(sandboxBinary, []byte("#!/bin/bash\necho 'test'\n"), models.DefaultDirOrExecPerm)
	require.NoError(t, err)

	// Create a different binary (not in our sandbox)
	otherBinary := path.Join(t.TempDir(), "other-binary")
	err = os.WriteFile(otherBinary, []byte("#!/bin/bash\necho 'other'\n"), models.DefaultDirOrExecPerm)
	require.NoError(t, err)

	// Create symlink that points to a different binary (not ours)
	systemBinary := path.Join(models.SystemBinDir, "test-binary")
	err = os.Symlink(otherBinary, systemBinary)
	require.NoError(t, err)

	// Verify symlink points to the other binary
	linkTarget, err := os.Readlink(systemBinary)
	require.NoError(t, err)
	require.Equal(t, otherBinary, linkTarget)

	//
	// When
	//

	// Execute RemoveConfiguration
	err = installer.RemoveConfiguration()

	//
	// Then
	//
	require.NoError(t, err)

	// Verify symlink is NOT removed (because it doesn't point to our binary)
	_, err = os.Lstat(systemBinary)
	require.NoError(t, err, "Symlink should NOT be removed because it points to another binary")

	// Verify it still points to the other binary
	linkTarget, err = os.Readlink(systemBinary)
	require.NoError(t, err)
	require.Equal(t, otherBinary, linkTarget)

	// Clean up the symlink we created
	t.Cleanup(func() {
		_ = os.Remove(systemBinary)
	})
}

func Test_BaseInstaller_RestoreConfiguration_MultipleBinaries(t *testing.T) {
	testutil.ResetTestEnvironment(t)

	//
	// Given
	//

	// Create a test installer with actual file manager
	fsxManager, err := fsx.NewManager()
	require.NoError(t, err)

	software := &ArtifactMetadata{
		Name: "test-software",
		Versions: map[Version]VersionDetails{
			"1.0.0": {
				Binaries: []BinaryDetail{
					{Name: "binary1"},
					{Name: "binary2"},
					{Name: "subdir/binary3"},
				},
			},
		},
	}

	installer := &baseInstaller{
		software:             software,
		versionToBeInstalled: "1.0.0",
		fileManager:          fsxManager,
	}

	// Create sandbox directory structure
	sandboxBinDir := models.Paths().SandboxBinDir
	err = os.MkdirAll(sandboxBinDir, models.DefaultDirOrExecPerm)
	require.NoError(t, err)

	// Create binaries in sandbox
	sandboxBinary1 := path.Join(sandboxBinDir, "binary1")
	err = os.WriteFile(sandboxBinary1, []byte("#!/bin/bash\necho 'binary1'\n"), models.DefaultDirOrExecPerm)
	require.NoError(t, err)

	sandboxBinary2 := path.Join(sandboxBinDir, "binary2")
	err = os.WriteFile(sandboxBinary2, []byte("#!/bin/bash\necho 'binary2'\n"), models.DefaultDirOrExecPerm)
	require.NoError(t, err)

	sandboxBinary3 := path.Join(sandboxBinDir, "binary3")
	err = os.WriteFile(sandboxBinary3, []byte("#!/bin/bash\necho 'binary3'\n"), models.DefaultDirOrExecPerm)
	require.NoError(t, err)

	// Create symlinks for all binaries that point to our sandbox binaries
	systemBinary1 := path.Join(models.SystemBinDir, "binary1")
	err = os.Symlink(sandboxBinary1, systemBinary1)
	require.NoError(t, err)

	systemBinary2 := path.Join(models.SystemBinDir, "binary2")
	err = os.Symlink(sandboxBinary2, systemBinary2)
	require.NoError(t, err)

	systemBinary3 := path.Join(models.SystemBinDir, "binary3")
	err = os.Symlink(sandboxBinary3, systemBinary3)
	require.NoError(t, err)

	//
	// When
	//

	// Execute RemoveConfiguration
	err = installer.RemoveConfiguration()

	//
	// Then
	//
	require.NoError(t, err)

	// Verify all symlinks are removed
	_, err = os.Lstat(systemBinary1)
	require.True(t, os.IsNotExist(err), "Symlink for binary1 should be removed")
	_, err = os.Lstat(systemBinary2)
	require.True(t, os.IsNotExist(err), "Symlink for binary2 should be removed")
	_, err = os.Lstat(systemBinary3)
	require.True(t, os.IsNotExist(err), "Symlink for binary3 should be removed")

	// Verify all sandbox binaries still exist
	_, err = os.Stat(sandboxBinary1)
	require.NoError(t, err, "Sandbox binary1 should still exist")
	_, err = os.Stat(sandboxBinary2)
	require.NoError(t, err, "Sandbox binary2 should still exist")
	_, err = os.Stat(sandboxBinary3)
	require.NoError(t, err, "Sandbox binary3 should still exist")
}

func Test_BaseInstaller_RestoreConfiguration_SymlinkError(t *testing.T) {
	testutil.RequireChattrSupport(t)
	testutil.ResetTestEnvironment(t)

	//
	// Given
	//

	// Create a test installer with actual file manager
	fsxManager, err := fsx.NewManager()
	require.NoError(t, err)

	software := &ArtifactMetadata{
		Name: "test-software",
		Versions: map[Version]VersionDetails{
			"1.0.0": {
				Binaries: []BinaryDetail{
					{Name: "test-binary"},
				},
			},
		},
	}

	installer := &baseInstaller{
		software:             software,
		versionToBeInstalled: "1.0.0",
		fileManager:          fsxManager,
	}

	// Create sandbox directory structure
	sandboxBinDir := models.Paths().SandboxBinDir
	err = os.MkdirAll(sandboxBinDir, models.DefaultDirOrExecPerm)
	require.NoError(t, err)

	sandboxBinary := path.Join(sandboxBinDir, "test-binary")
	err = os.WriteFile(sandboxBinary, []byte("#!/bin/bash\necho 'test'\n"), models.DefaultDirOrExecPerm)
	require.NoError(t, err)

	// Create symlink in system bin directory
	systemBinary := path.Join(models.SystemBinDir, "test-binary")
	err = os.Symlink(sandboxBinary, systemBinary)
	require.NoError(t, err)

	// Remove write permissions from system bin directory
	cmd := exec.Command("chattr", "+i", models.SystemBinDir)
	err = cmd.Run()
	require.NoError(t, err, "Failed to make system bin directory read-only")

	// Restore permissions after test
	t.Cleanup(func() {
		_ = exec.Command("chattr", "-i", models.SystemBinDir).Run()
		_ = os.Remove(systemBinary)
	})

	//
	// When
	//

	// Execute RemoveConfiguration - should fail due to read-only system bin directory
	err = installer.RemoveConfiguration()

	//
	// Then
	//
	require.Error(t, err)
	require.True(t, errorx.IsOfType(err, UninstallationError))
}

func Test_BaseInstaller_RestoreConfiguration_VersionNotFound(t *testing.T) {
	testutil.ResetTestEnvironment(t)

	//
	// Given
	//

	// Create a test installer with actual file manager
	fsxManager, err := fsx.NewManager()
	require.NoError(t, err)

	software := &ArtifactMetadata{
		Name: "test-software",
		Versions: map[Version]VersionDetails{
			"1.0.0": {
				Binaries: []BinaryDetail{
					{Name: "test-binary"},
				},
			},
		},
	}

	installer := &baseInstaller{
		software:             software,
		versionToBeInstalled: "2.0.0", // Version not in metadata
		fileManager:          fsxManager,
	}

	//
	// When
	//

	// Execute RemoveConfiguration with non-existent version
	err = installer.RemoveConfiguration()

	//
	// Then
	//
	require.Error(t, err)
	require.True(t, errorx.IsOfType(err, UninstallationError))
}

func Test_BaseInstaller_RestoreConfiguration_NoSymlinks(t *testing.T) {
	testutil.ResetTestEnvironment(t)

	//
	// Given
	//

	// Create a test installer with actual file manager
	fsxManager, err := fsx.NewManager()
	require.NoError(t, err)

	software := &ArtifactMetadata{
		Name: "test-software",
		Versions: map[Version]VersionDetails{
			"1.0.0": {
				Binaries: []BinaryDetail{
					{Name: "test-binary"},
				},
			},
		},
	}

	installer := &baseInstaller{
		software:             software,
		versionToBeInstalled: "1.0.0",
		fileManager:          fsxManager,
	}

	// Create sandbox directory structure but no symlinks
	sandboxBinDir := models.Paths().SandboxBinDir
	err = os.MkdirAll(sandboxBinDir, models.DefaultDirOrExecPerm)
	require.NoError(t, err)

	sandboxBinary := path.Join(sandboxBinDir, "test-binary")
	err = os.WriteFile(sandboxBinary, []byte("#!/bin/bash\necho 'test'\n"), models.DefaultDirOrExecPerm)
	require.NoError(t, err)

	//
	// When
	//

	// Execute RemoveConfiguration - should succeed even with no symlinks
	err = installer.RemoveConfiguration()

	//
	// Then
	//
	require.NoError(t, err)

	// Verify sandbox binary still exists
	_, err = os.Stat(sandboxBinary)
	require.NoError(t, err, "Sandbox binary should still exist")
}

// ── MachineRuntime fast-path tests ───────────────────────────────────────────

// fakeMachineRuntime is a test double for the MachineRuntime interface.
// It records how many times SoftwareState is called so tests can assert
// whether the fast-path was taken (call count > 0) or disk was hit (call count == 0).
type fakeMachineRuntime struct {
	sw    state.SoftwareState
	ok    bool
	calls atomic.Int32
}

func (f *fakeMachineRuntime) SoftwareState(_ string) (state.SoftwareState, bool) {
	f.calls.Add(1)
	return f.sw, f.ok
}

// newMinimalInstaller returns the smallest valid baseInstaller for fast-path testing —
// no archives, binaries, or configs so VerifyInstallation falls back gracefully.
func newMinimalInstaller(mr MachineRuntime) *baseInstaller {
	fsxMgr, _ := fsx.NewManager()
	bi := &baseInstaller{
		software:             (&ArtifactMetadata{Name: "test-tool"}).withPlatform("linux", "amd64"),
		fileManager:          fsxMgr,
		versionToBeInstalled: "1.0.0",
		machineRuntime:       mr,
	}
	bi.verifyInstalled = bi.verifySandboxBinaries
	bi.verifyConfigured = bi.verifySandboxConfigs
	return bi
}

// Test_CheckInstallation_FastPath_InstalledAndConfigured verifies that when MachineRuntime
// returns a synced state (ok=true), IsInstalled/IsConfigured read from RSL without touching disk.
func Test_CheckInstallation_FastPath_InstalledAndConfigured(t *testing.T) {
	mr := &fakeMachineRuntime{
		sw: state.SoftwareState{Name: "test-tool", Installed: true, Configured: true},
		ok: true,
	}
	bi := newMinimalInstaller(mr)

	installed, err := bi.IsInstalled()
	require.NoError(t, err)
	assert.True(t, installed, "should report installed from RSL state")

	configured, err := bi.IsConfigured()
	require.NoError(t, err)
	assert.True(t, configured, "should report configured from RSL state")

	// SoftwareState was called exactly once — the result was cached in softwareState
	// so subsequent calls do not re-query the runtime.
	assert.Equal(t, int32(1), mr.calls.Load(), "runtime should be queried once then cached")
}

// Test_CheckInstallation_FastPath_NotInstalled verifies that RSL can report a component
// as present-but-not-installed, and that value is honoured without disk I/O.
func Test_CheckInstallation_FastPath_NotInstalled(t *testing.T) {
	mr := &fakeMachineRuntime{
		sw: state.SoftwareState{Name: "test-tool", Installed: false, Configured: false},
		ok: true,
	}
	bi := newMinimalInstaller(mr)

	installed, err := bi.IsInstalled()
	require.NoError(t, err)
	assert.False(t, installed, "RSL reports not installed")
	assert.Equal(t, int32(1), mr.calls.Load())
}

// Test_CheckInstallation_FallbackToDisk_WhenRSLNotReady verifies that when MachineRuntime
// returns ok=false (RSL not yet synced), checkInstallation falls through to disk verification.
func Test_CheckInstallation_FallbackToDisk_WhenRSLNotReady(t *testing.T) {
	mr := &fakeMachineRuntime{ok: false} // RSL not initialised yet
	bi := newMinimalInstaller(mr)

	// No binaries installed in the test environment — disk check returns not-installed, no error.
	installed, err := bi.IsInstalled()
	require.NoError(t, err)
	assert.False(t, installed, "disk fallback should report not installed in test env")
	assert.Equal(t, int32(1), mr.calls.Load(), "runtime was still queried once before falling through")
}

// Test_CheckInstallation_FallbackToDisk_WhenNilRuntime verifies that a nil MachineRuntime
// (standalone CLI mode) falls through to disk verification without panicking.
func Test_CheckInstallation_FallbackToDisk_WhenNilRuntime(t *testing.T) {
	bi := newMinimalInstaller(nil)

	installed, err := bi.IsInstalled()
	require.NoError(t, err)
	assert.False(t, installed, "disk fallback should report not installed in test env")
}

// Test_CheckInstallation_StateIsCached verifies that softwareState is populated on the
// first call and reused on subsequent calls — the runtime is not queried again.
func Test_CheckInstallation_StateIsCached(t *testing.T) {
	mr := &fakeMachineRuntime{
		sw: state.SoftwareState{Name: "test-tool", Installed: true, Configured: true},
		ok: true,
	}
	bi := newMinimalInstaller(mr)

	for i := 0; i < 5; i++ {
		_, _ = bi.IsInstalled()
		_, _ = bi.IsConfigured()
	}

	assert.Equal(t, int32(1), mr.calls.Load(), "runtime should only be consulted once; subsequent calls use cached state")
}

// installFile renames the copy into place, so a running binary at dst (an
// operator's `watch kubectl ...`) does not make it fail with text file busy.
func Test_BaseInstaller_installFile_ReplacesARunningBinary(t *testing.T) {
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skipf("no sleep binary to run: %v", err)
	}
	fsxManager, err := fsx.NewManager()
	require.NoError(t, err)
	b := &baseInstaller{fileManager: fsxManager}

	dir := t.TempDir()
	dst := filepath.Join(dir, "bin", "kubectl")
	require.NoError(t, b.installFile(sleep, dst, models.DefaultDirOrExecPerm))
	cmd := exec.Command(dst, "30")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	src := filepath.Join(dir, "kubectl-new")
	require.NoError(t, os.WriteFile(src, []byte("new-binary"), 0o644))

	require.NoError(t, b.installFile(src, dst, models.DefaultDirOrExecPerm))

	got, err := os.ReadFile(dst)
	require.NoError(t, err)
	require.Equal(t, "new-binary", string(got))
	info, err := os.Stat(dst)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(models.DefaultDirOrExecPerm), info.Mode().Perm())
}
