// SPDX-License-Identifier: Apache-2.0

package common

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	promptImportPath = "github.com/hashgraph/solo-weaver/internal/ui/prompt"
	commonImportPath = "github.com/hashgraph/solo-weaver/cmd/cli/commands/common"
)

// Files under cmd/cli/commands that may call prompt.RunConfirm without ShouldConfirm.
var confirmWithoutShouldConfirm = map[string]string{
	"consensus/node/install.go": "fails closed: with no question, the genesis key needs " +
		"--allow-genesis-admin-key and --recreate-pvcs needs a terminal or --force",
	"common/gated_feature.go": "a yes/no value choice with a default, not a confirmation of a destructive action",
}

// A destructive confirmation decided with prompt.ShouldPrompt alone is skipped for
// --output json on a terminal. Every file that asks with prompt.RunConfirm must decide
// with ShouldConfirm, and must not call prompt.ShouldPrompt itself.
func TestRunConfirmCallersUseShouldConfirm(t *testing.T) {
	seen := map[string]bool{}
	root := ".."
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		refs, err := promptRefs(path)
		if err != nil {
			return err
		}
		if !refs.runConfirm {
			return nil
		}
		seen[rel] = true
		if _, ok := confirmWithoutShouldConfirm[rel]; ok {
			return nil
		}
		assert.True(t, refs.shouldConfirm, "%s calls prompt.RunConfirm; decide with common.ShouldConfirm", rel)
		assert.False(t, refs.shouldPrompt, "%s calls prompt.RunConfirm; use common.ShouldConfirm, not prompt.ShouldPrompt", rel)
		return nil
	})
	require.NoError(t, err)

	for rel := range confirmWithoutShouldConfirm {
		assert.True(t, seen[rel], "%s no longer calls prompt.RunConfirm; drop it from confirmWithoutShouldConfirm", rel)
	}
}

type fileRefs struct{ runConfirm, shouldPrompt, shouldConfirm bool }

// promptRefs reports which of prompt.RunConfirm, prompt.ShouldPrompt and ShouldConfirm
// a file refers to, called or passed as a value.
func promptRefs(path string) (fileRefs, error) {
	f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		return fileRefs{}, err
	}
	names := map[string]string{}
	for _, imp := range f.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			return fileRefs{}, err
		}
		name := filepath.Base(p)
		if imp.Name != nil {
			name = imp.Name.Name
		}
		names[p] = name
	}
	var refs fileRefs
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SelectorExpr:
			id, ok := x.X.(*ast.Ident)
			if !ok {
				return true
			}
			switch {
			case id.Name == names[promptImportPath] && x.Sel.Name == "RunConfirm":
				refs.runConfirm = true
			case id.Name == names[promptImportPath] && x.Sel.Name == "ShouldPrompt":
				refs.shouldPrompt = true
			case id.Name == names[commonImportPath] && x.Sel.Name == "ShouldConfirm":
				refs.shouldConfirm = true
			}
		case *ast.Ident:
			if f.Name.Name == "common" && x.Name == "ShouldConfirm" {
				refs.shouldConfirm = true
			}
		}
		return true
	})
	return refs, nil
}
