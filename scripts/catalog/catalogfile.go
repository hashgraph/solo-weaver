// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/joomcode/errorx"
	"gopkg.in/yaml.v3"

	"github.com/hashgraph/solo-weaver/pkg/software"
)

// Catalog files are edited as text, so comments, quoting and blank lines stay
// as a person wrote them. yaml.Node only locates the lines to change.

const (
	sectionHost    = "host"
	sectionCluster = "cluster"
	defaultsFile   = "defaults.yaml"
)

// versionBlock is one entry under a component's versions: in a catalog file,
// as 0-based line indexes. Start is the first comment line above the version
// key, or the key itself; End is one past the last line, before any trailing
// blank lines.
type versionBlock struct {
	Version         string
	Start, Key, End int
}

// versionBlocks returns the version entries of component in section (host or
// cluster), in file order. A component the file does not list has none.
func versionBlocks(data []byte, section, component string) ([]versionBlock, error) {
	if section != sectionHost && section != sectionCluster {
		return nil, errorx.IllegalArgument.New("section %q is not %s or %s", section, sectionHost, sectionCluster)
	}
	root, err := parseDoc(data)
	if err != nil {
		return nil, err
	}
	items := mapValue(root, section)
	if isNull(items) {
		return nil, nil
	}
	if items.Kind != yaml.SequenceNode {
		return nil, errorx.IllegalFormat.New("%s: is not a list", section)
	}
	lines := splitLines(data)
	var blocks []versionBlock
	found := false
	for _, item := range items.Content {
		if scalarValue(mapValue(item, "name")) != component {
			continue
		}
		if found {
			return nil, errorx.IllegalFormat.New("%s lists %s twice", section, component)
		}
		found = true
		versions := mapValue(item, "versions")
		if isNull(versions) {
			continue
		}
		if versions.Kind != yaml.MappingNode || versions.Style&yaml.FlowStyle != 0 {
			return nil, errorx.IllegalFormat.New("%s %s: versions is not a block map", section, component)
		}
		for i := 0; i+1 < len(versions.Content); i += 2 {
			key := versions.Content[i]
			blocks = append(blocks, blockAt(lines, key.Value, key.Line-1, key.Column-1))
		}
	}
	return blocks, nil
}

// blockAt finds the lines of the version entry whose key is on line key at
// column col. The entry runs until the next content line indented no deeper
// than the key. YAML lets a comment sit at any column, so a comment never ends
// an entry; one indented deeper than the key extends it.
func blockAt(lines []string, version string, key, col int) versionBlock {
	b := versionBlock{Version: version, Start: key, Key: key}
	for b.Start > 0 && isCommentAt(lines[b.Start-1], col) {
		b.Start--
	}
	b.End = key + 1
	for i := key + 1; i < len(lines); i++ {
		text := strings.TrimSpace(lines[i])
		if text == "" {
			continue
		}
		if strings.HasPrefix(text, "#") {
			if indent(lines[i]) > col {
				b.End = i + 1
			}
			continue
		}
		if indent(lines[i]) <= col {
			break
		}
		b.End = i + 1
	}
	return b
}

func isCommentAt(line string, col int) bool {
	return indent(line) == col && strings.HasPrefix(strings.TrimSpace(line), "#")
}

func indent(line string) int {
	return len(line) - len(strings.TrimLeft(line, " "))
}

// insertAfter returns data with text inserted after block b. text is whole
// lines, each ending in a newline.
func insertAfter(data []byte, b versionBlock, text []byte) ([]byte, error) {
	lines := splitLines(data)
	if b.End < 1 || b.End > len(lines) {
		return nil, errorx.IllegalArgument.New("block %s ends at line %d of %d", b.Version, b.End, len(lines))
	}
	if len(text) == 0 || text[len(text)-1] != '\n' {
		return nil, errorx.IllegalArgument.New("inserted text must be whole lines")
	}
	var out bytes.Buffer
	for _, l := range lines[:b.End] {
		out.WriteString(l + "\n")
	}
	out.Write(text)
	out.WriteString(strings.Join(lines[b.End:], "\n"))
	return out.Bytes(), nil
}

// A host checksum line with a single-quoted value, the only form the host
// files use, and one whose value is empty.
var (
	checksumValueRE = regexp.MustCompile(`^(\s*checksum:\s*)'[^']*'(.*)$`)
	emptyChecksumRE = regexp.MustCompile(`^\s*checksum:\s*''`)
)

// cloneBlock returns host version block b renamed to version, with every whole
// occurrence of the old version (in URLs and "# from" comments too) replaced
// and every checksum emptied for task host-checksums to fill. Comments above
// the old key stay with it.
func cloneBlock(data []byte, b versionBlock, version string) ([]byte, error) {
	if _, err := strictVersion(version); err != nil {
		return nil, err
	}
	lines := splitLines(data)
	if b.Key < 0 || b.End > len(lines) || b.Key >= b.End {
		return nil, errorx.IllegalArgument.New("block %s spans lines %d to %d of %d", b.Version, b.Key, b.End, len(lines))
	}
	var out bytes.Buffer
	for i, l := range lines[b.Key:b.End] {
		l = replaceVersion(l, b.Version, version)
		if i == 0 && strings.TrimSpace(l) != version+":" {
			return nil, errorx.IllegalFormat.New("version key line %q is not %q", strings.TrimSpace(l), version+":")
		}
		if strings.Contains(l, "checksum:") {
			m := checksumValueRE.FindStringSubmatch(l)
			if m == nil {
				return nil, errorx.IllegalFormat.New("%s: checksum line %q is not single-quoted", b.Version, strings.TrimSpace(l))
			}
			l = m[1] + "''" + m[2]
		}
		out.WriteString(l + "\n")
	}
	return out.Bytes(), nil
}

// hasEmptyChecksum reports whether block b has a checksum: ” line, which is
// what task host-checksums fills.
func hasEmptyChecksum(data []byte, b versionBlock) bool {
	return slices.ContainsFunc(splitLines(data)[b.Key:b.End], emptyChecksumRE.MatchString)
}

// componentNames returns the names under section, in file order.
func componentNames(data []byte, section string) ([]string, error) {
	root, err := parseDoc(data)
	if err != nil {
		return nil, err
	}
	items := mapValue(root, section)
	if isNull(items) {
		return nil, nil
	}
	if items.Kind != yaml.SequenceNode {
		return nil, errorx.IllegalFormat.New("%s: is not a list", section)
	}
	var names []string
	for _, item := range items.Content {
		name := scalarValue(mapValue(item, "name"))
		if name == "" {
			return nil, errorx.IllegalFormat.New("%s: an entry has no name", section)
		}
		names = append(names, name)
	}
	return names, nil
}

// topLevelKeys returns the keys of a catalog file's root map, in file order.
func topLevelKeys(data []byte) ([]string, error) {
	root, err := parseDoc(data)
	if err != nil {
		return nil, err
	}
	var keys []string
	for i := 0; i+1 < len(root.Content); i += 2 {
		keys = append(keys, root.Content[i].Value)
	}
	return keys, nil
}

// kubernetesMinors returns the minors a catalog file's kubernetes: list names,
// with the 0-based line of each minor's value.
func kubernetesMinors(data []byte) (map[string]int, error) {
	root, err := parseDoc(data)
	if err != nil {
		return nil, err
	}
	out := map[string]int{}
	list := mapValue(root, "kubernetes")
	if isNull(list) {
		return out, nil
	}
	if list.Kind != yaml.SequenceNode {
		return nil, errorx.IllegalFormat.New("kubernetes: is not a list")
	}
	for _, entry := range list.Content {
		v := mapValue(entry, "minor")
		if v == nil || v.Value == "" {
			return nil, errorx.IllegalFormat.New("a kubernetes entry has no minor")
		}
		out[v.Value] = v.Line - 1
	}
	return out, nil
}

// setDefault returns defaults.yaml data with section's default for name set
// to version. The value keeps its quoting.
func setDefault(data []byte, section, name, version string) ([]byte, error) {
	if _, err := strictVersion(version); err != nil {
		return nil, err
	}
	root, err := parseDoc(data)
	if err != nil {
		return nil, err
	}
	v := mapValue(mapValue(root, section), name)
	if v == nil || v.Kind != yaml.ScalarNode {
		return nil, errorx.IllegalFormat.New("%s has no %s default for %s", defaultsFile, section, name)
	}
	lines := splitLines(data)
	line := lines[v.Line-1]
	col := v.Column - 1
	if col >= len(line) {
		return nil, errorx.IllegalFormat.New("%s line %d: no value at column %d", defaultsFile, v.Line, v.Column)
	}
	start := col
	if line[col] == '"' || line[col] == '\'' {
		start++
	}
	if !strings.HasPrefix(line[start:], v.Value) {
		return nil, errorx.IllegalFormat.New("%s line %d: value %q is not at column %d", defaultsFile, v.Line, v.Value, v.Column)
	}
	lines[v.Line-1] = line[:start] + version + line[start+len(v.Value):]
	return []byte(strings.Join(lines, "\n")), nil
}

// writeCatalogFiles writes edits (file name to content) into the catalog dir.
// A file whose content is unchanged is not written. The whole catalog, with
// the edits, must load before anything is written, and must load again after.
// It returns the names of the files written, sorted.
func writeCatalogFiles(dir string, edits map[string][]byte) ([]string, error) {
	var changed []string
	for _, name := range sortedKeys(edits) {
		if name != filepath.Base(name) || !strings.HasSuffix(name, ".yaml") || strings.HasPrefix(name, ".") {
			return nil, errorx.IllegalArgument.New("catalog file name %q must be a plain *.yaml name", name)
		}
		old, err := os.ReadFile(filepath.Join(dir, name))
		switch {
		case err == nil:
			if bytes.Equal(old, edits[name]) {
				continue
			}
		case errors.Is(err, fs.ErrNotExist):
		default:
			return nil, errorx.ExternalError.Wrap(err, "read %s", name)
		}
		changed = append(changed, name)
	}
	if len(changed) == 0 {
		return nil, nil
	}

	if err := loadWithEdits(dir, edits); err != nil {
		return nil, err
	}
	for _, name := range changed {
		if err := writeAtomic(filepath.Join(dir, name), edits[name]); err != nil {
			return nil, err
		}
	}
	for _, name := range changed {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return nil, errorx.ExternalError.Wrap(err, "read back %s", name)
		}
		if !bytes.Equal(got, edits[name]) {
			return nil, errorx.IllegalState.New("%s does not hold what was written", name)
		}
	}
	if _, err := software.LoadCatalogDir(dir); err != nil {
		return nil, errorx.IllegalState.Wrap(err, "the catalog in %s does not load after writing %s", dir, strings.Join(changed, ", "))
	}
	return changed, nil
}

// loadWithEdits loads a copy of the catalog dir with the edits applied.
func loadWithEdits(dir string, edits map[string][]byte) error {
	stage, err := os.MkdirTemp("", "catalog-stage-")
	if err != nil {
		return errorx.ExternalError.Wrap(err, "create a staging dir")
	}
	defer os.RemoveAll(stage)
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		return errorx.ExternalError.Wrap(err, "list %s", dir)
	}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return errorx.ExternalError.Wrap(err, "read %s", f)
		}
		if err := os.WriteFile(filepath.Join(stage, filepath.Base(f)), data, 0o644); err != nil {
			return errorx.ExternalError.Wrap(err, "stage %s", f)
		}
	}
	for name, data := range edits {
		if err := os.WriteFile(filepath.Join(stage, name), data, 0o644); err != nil {
			return errorx.ExternalError.Wrap(err, "stage %s", name)
		}
	}
	if _, err := software.LoadCatalogDir(stage); err != nil {
		return errorx.IllegalFormat.Wrap(err, "refusing to write: the edited catalog does not load")
	}
	return nil
}

// writeAtomic writes data to path through a temp file in the same dir. The
// temp name does not end in .yaml, so neither go:embed catalog/*.yaml nor the
// loader picks up one left behind by a crash.
func writeAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-")
	if err != nil {
		return errorx.ExternalError.Wrap(err, "create a temp file for %s", path)
	}
	name := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(name)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return errorx.ExternalError.Wrap(err, "write %s", name)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return errorx.ExternalError.Wrap(err, "sync %s", name)
	}
	if err := tmp.Close(); err != nil {
		return errorx.ExternalError.Wrap(err, "close %s", name)
	}
	if err := os.Chmod(name, 0o644); err != nil {
		return errorx.ExternalError.Wrap(err, "chmod %s", name)
	}
	if err := os.Rename(name, path); err != nil {
		return errorx.ExternalError.Wrap(err, "rename %s to %s", name, path)
	}
	ok = true
	return nil
}

// parseDoc returns the root map of a YAML file.
func parseDoc(data []byte) (*yaml.Node, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, errorx.IllegalFormat.Wrap(err, "parse catalog file")
	}
	if len(doc.Content) == 0 {
		return &yaml.Node{Kind: yaml.MappingNode}, nil
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, errorx.IllegalFormat.New("catalog file is not a map")
	}
	return root, nil
}

func mapValue(n *yaml.Node, key string) *yaml.Node {
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	return nil
}

// isNull reports a missing key or one with no value, which the loader reads as
// an empty list.
func isNull(n *yaml.Node) bool {
	return n == nil || (n.Kind == yaml.ScalarNode && n.Tag == "!!null")
}

func scalarValue(n *yaml.Node) string {
	if n == nil {
		return ""
	}
	return n.Value
}

// splitLines splits data on newlines; a final newline gives a last empty line,
// so joining with "\n" gives data back.
func splitLines(data []byte) []string {
	return strings.Split(string(data), "\n")
}
