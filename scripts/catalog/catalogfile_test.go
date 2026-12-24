// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const blocksDoc = `host:

- name: cri-o
  versions:
    # first
    1.36.5:
      binaries:
        - name: 'crio'

          linux: {amd64: {algorithm: 'sha256', checksum: 'a'}}
    # second
    1.36.7:
      binaries:
        - name: 'crio'
          linux:
            amd64:
              algorithm: 'sha256'
              checksum: 'b' # from https://example.com/v1.36.7.sha256sum

# between components
- name: kubelet
  versions:
    1.36.5:
      configs:
        - name: 'kubelet.service'
          algorithm: 'sha512'
          checksum: ''
`

func TestVersionBlocks(t *testing.T) {
	blocks, err := versionBlocks([]byte(blocksDoc), sectionHost, "cri-o")
	require.NoError(t, err)
	assert.Equal(t, []versionBlock{
		{Version: "1.36.5", Start: 4, Key: 5, End: 10},
		{Version: "1.36.7", Start: 10, Key: 11, End: 18},
	}, blocks)

	blocks, err = versionBlocks([]byte(blocksDoc), sectionHost, "kubelet")
	require.NoError(t, err)
	assert.Equal(t, []versionBlock{{Version: "1.36.5", Start: 22, Key: 22, End: 27}}, blocks, "the last block ends before the final newline")

	blocks, err = versionBlocks([]byte(blocksDoc), sectionHost, "kubectl")
	require.NoError(t, err)
	assert.Empty(t, blocks)
	blocks, err = versionBlocks([]byte(blocksDoc), sectionCluster, "cri-o")
	require.NoError(t, err)
	assert.Empty(t, blocks)
}

// YAML lets a comment sit at any column, so one inside a block, even at
// column 0, must not end the block.
func TestVersionBlocks_CommentInsideABlock(t *testing.T) {
	doc := "host:\n- name: cri-o\n  versions:\n    1.36.5:\n      archives:\n# note at column 0\n        - name: 'a'\n      # deeper note\n    # head of the next\n    1.36.7:\n      binaries: []\n"
	blocks, err := versionBlocks([]byte(doc), sectionHost, "cri-o")
	require.NoError(t, err)
	assert.Equal(t, []versionBlock{
		{Version: "1.36.5", Start: 3, Key: 3, End: 8},
		{Version: "1.36.7", Start: 8, Key: 9, End: 11},
	}, blocks)
}

func TestOnlyAddsVersions(t *testing.T) {
	before := []byte("host:\n- name: cri-o\n  versions:\n    1.36.5:\n      archives:\n        - name: 'a'\n")
	require.NoError(t, onlyAddsVersions(before, append(append([]byte{}, before...), "    1.36.7:\n      archives: []\n"...)))
	cut := []byte("host:\n- name: cri-o\n  versions:\n    1.36.5:\n      archives:\n    1.36.7:\n        - name: 'a'\n")
	err := onlyAddsVersions(before, cut)
	assert.True(t, errorx.IsOfType(err, errorx.IllegalState), "%v", err)
	assert.ErrorContains(t, err, "the edit changes cri-o 1.36.5")
	_, err = hostVersions([]byte("host: ["))
	assert.True(t, errorx.IsOfType(err, errorx.IllegalFormat), "%v", err)
}

func TestVersionBlocks_Rejects(t *testing.T) {
	tests := []struct {
		name, section, doc string
		typ                *errorx.Type
	}{
		{"unknown section", "kubernetes", blocksDoc, errorx.IllegalArgument},
		{"not yaml", sectionHost, "host: [", errorx.IllegalFormat},
		{"section not a list", sectionHost, "host: {a: b}", errorx.IllegalFormat},
		{"flow versions", sectionHost, "host:\n- name: cri-o\n  versions: {1.36.5: {}}\n", errorx.IllegalFormat},
		{"component twice", sectionHost, "host:\n- name: cri-o\n- name: cri-o\n", errorx.IllegalFormat},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := versionBlocks([]byte(tt.doc), tt.section, "cri-o")
			assert.True(t, errorx.IsOfType(err, tt.typ), "%v", err)
		})
	}
}

func TestCloneBlock(t *testing.T) {
	data := []byte(blocksDoc)
	blocks, err := versionBlocks(data, sectionHost, "cri-o")
	require.NoError(t, err)

	got, err := cloneBlock(data, blocks[1], "1.36.10")
	require.NoError(t, err)
	assert.Equal(t, `    1.36.10:
      binaries:
        - name: 'crio'
          linux:
            amd64:
              algorithm: 'sha256'
              checksum: '' # from https://example.com/v1.36.10.sha256sum
`, string(got), "the comment above the old key is not copied")

	_, err = cloneBlock(data, blocks[0], "1.36.10")
	assert.True(t, errorx.IsOfType(err, errorx.IllegalFormat), "a flow-style checksum is refused: %v", err)
	_, err = cloneBlock(data, blocks[1], "v1.36.10")
	assert.True(t, errorx.IsOfType(err, errorx.IllegalFormat), "%v", err)
	_, err = cloneBlock(data, versionBlock{Version: "1.36.7", Key: 11, End: 99}, "1.36.10")
	assert.True(t, errorx.IsOfType(err, errorx.IllegalArgument), "%v", err)
	_, err = cloneBlock(data, versionBlock{Version: "1.36.9", Key: 11, End: 18}, "1.36.10")
	assert.True(t, errorx.IsOfType(err, errorx.IllegalFormat), "a block whose key is not its version: %v", err)
}

func TestInsertAfter(t *testing.T) {
	data := []byte(blocksDoc)
	blocks, err := versionBlocks(data, sectionHost, "kubelet")
	require.NoError(t, err)
	got, err := insertAfter(data, blocks[0], []byte("    1.36.6:\n      configs: []\n"))
	require.NoError(t, err)
	assert.True(t, strings.HasSuffix(string(got), "checksum: ''\n    1.36.6:\n      configs: []\n"), string(got))

	blocks, err = versionBlocks(data, sectionHost, "cri-o")
	require.NoError(t, err)
	got, err = insertAfter(data, blocks[1], []byte("    1.36.8: {}\n"))
	require.NoError(t, err)
	assert.Contains(t, string(got), "sha256sum\n    1.36.8: {}\n\n# between components\n", "blank line and comment stay with the gap")

	_, err = insertAfter(data, blocks[1], []byte("    1.36.8: {}"))
	assert.True(t, errorx.IsOfType(err, errorx.IllegalArgument), "%v", err)
	_, err = insertAfter(data, versionBlock{End: 0}, []byte("x\n"))
	assert.True(t, errorx.IsOfType(err, errorx.IllegalArgument), "%v", err)
}

func TestHasEmptyChecksum(t *testing.T) {
	data := []byte(blocksDoc)
	crio, err := versionBlocks(data, sectionHost, "cri-o")
	require.NoError(t, err)
	kubelet, err := versionBlocks(data, sectionHost, "kubelet")
	require.NoError(t, err)
	assert.False(t, hasEmptyChecksum(data, crio[1]))
	assert.True(t, hasEmptyChecksum(data, kubelet[0]))
}

func TestSetDefault(t *testing.T) {
	data := []byte("host:\n  cri-o: \"1.35.2\"   # pinned\n  kubelet: '1.35.1'\n  kubectl: 1.35.1\ncluster:\n  cri-o: \"9.9.9\"\n")
	got, err := setDefault(data, sectionHost, "cri-o", "1.35.4")
	require.NoError(t, err)
	got, err = setDefault(got, sectionHost, "kubelet", "1.35.3")
	require.NoError(t, err)
	got, err = setDefault(got, sectionHost, "kubectl", "1.35.3")
	require.NoError(t, err)
	assert.Equal(t, "host:\n  cri-o: \"1.35.4\"   # pinned\n  kubelet: '1.35.3'\n  kubectl: 1.35.3\ncluster:\n  cri-o: \"9.9.9\"\n", string(got))

	_, err = setDefault(data, sectionHost, "kubeadm", "1.35.3")
	assert.True(t, errorx.IsOfType(err, errorx.IllegalFormat), "%v", err)
	_, err = setDefault(data, sectionHost, "kubelet", "1.35")
	assert.True(t, errorx.IsOfType(err, errorx.IllegalFormat), "%v", err)
}

func TestWriteCatalogFiles(t *testing.T) {
	dir := fixtureWith(t)
	before := modTimes(t, dir)
	same := []byte(readFile(t, filepath.Join(dir, "cluster.yaml")))

	changed, err := writeCatalogFiles(dir, map[string][]byte{"cluster.yaml": same})
	require.NoError(t, err)
	assert.Empty(t, changed)
	assert.Equal(t, before, modTimes(t, dir), "an unchanged file is not rewritten")

	edited := []byte(strings.Replace(string(same), "checksum: 'm1'", "checksum: 'm9'", 1))
	changed, err = writeCatalogFiles(dir, map[string][]byte{
		"cluster.yaml": edited,
		"cilium.yaml":  []byte(readFile(t, filepath.Join(dir, "cilium.yaml"))),
		"extra.yaml":   []byte("# SPDX-License-Identifier: Apache-2.0\n\nhost: []\n"),
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"cluster.yaml", "extra.yaml"}, changed, "sorted, unchanged ones left out")
	assert.Equal(t, string(edited), readFile(t, filepath.Join(dir, "cluster.yaml")))
	leftovers, err := filepath.Glob(filepath.Join(dir, ".*"))
	require.NoError(t, err)
	assert.Empty(t, leftovers, "no temp files left")
	info, err := os.Stat(filepath.Join(dir, "extra.yaml"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o644), info.Mode().Perm())
}

func TestWriteCatalogFiles_Refuses(t *testing.T) {
	dir := fixtureWith(t)
	before := modTimes(t, dir)
	broken := []byte(strings.Replace(readFile(t, filepath.Join(dir, "cluster.yaml")), "checksum: 'm1'", "checksum: ''", 1))
	_, err := writeCatalogFiles(dir, map[string][]byte{"cluster.yaml": broken, "extra.yaml": []byte("x: 1\n")})
	assert.True(t, errorx.IsOfType(err, errorx.IllegalFormat), "%v", err)
	assert.Contains(t, err.Error(), "refusing to write")
	assert.Equal(t, before, modTimes(t, dir), "nothing written when the result does not load")

	for _, name := range []string{"../cluster.yaml", "sub/cluster.yaml", "cluster.yml", ".hidden.yaml", ""} {
		_, err := writeCatalogFiles(dir, map[string][]byte{name: []byte("x")})
		assert.True(t, errorx.IsOfType(err, errorx.IllegalArgument), "%q: %v", name, err)
	}
	assert.Equal(t, before, modTimes(t, dir))
}

func TestWriteAtomic_TempNameIsNotYAML(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "target.yaml"), 0o755))
	err := writeAtomic(filepath.Join(dir, "target.yaml"), []byte("x"))
	require.Error(t, err, "renaming over a directory fails")
	leftovers, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	require.NoError(t, err)
	assert.Equal(t, []string{filepath.Join(dir, "target.yaml")}, leftovers)
	hidden, err := filepath.Glob(filepath.Join(dir, ".*"))
	require.NoError(t, err)
	assert.Empty(t, hidden, "the temp file is removed on failure")
}

func TestKubernetesMinorsAndKeys(t *testing.T) {
	minors, err := kubernetesMinors([]byte("kubernetes:\n\n- minor: '1.36'\n  charts: {}\nhost: []\n"))
	require.NoError(t, err)
	assert.Equal(t, map[string]int{"1.36": 2}, minors)
	minors, err = kubernetesMinors([]byte("kubernetes:\nhost: []\n"))
	require.NoError(t, err)
	assert.Empty(t, minors)
	_, err = kubernetesMinors([]byte("kubernetes:\n- charts: {}\n"))
	assert.True(t, errorx.IsOfType(err, errorx.IllegalFormat), "%v", err)

	keys, err := topLevelKeys([]byte("kubernetes: []\nhost: []\n"))
	require.NoError(t, err)
	assert.Equal(t, []string{"kubernetes", "host"}, keys)
	_, err = topLevelKeys([]byte("- a\n"))
	assert.True(t, errorx.IsOfType(err, errorx.IllegalFormat), "%v", err)

	_, err = componentNames([]byte("host:\n- versions: {}\n"), sectionHost)
	assert.True(t, errorx.IsOfType(err, errorx.IllegalFormat), "%v", err)
}
