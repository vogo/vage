/*
 * Licensed to the Apache Software Foundation (ASF) under one or more
 * contributor license agreements.  See the NOTICE file distributed with
 * this work for additional information regarding copyright ownership.
 * The ASF licenses this file to You under the Apache License, Version 2.0
 * (the "License"); you may not use this file except in compliance with
 * the License.  You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package integrations_test

import (
	"go/importer"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// Load both packages with one importer so aliases share type identity.
func TestSchemaFacadeCompatibility(t *testing.T) {
	const facade = modulePath + "/schema"
	cmd := exec.CommandContext(t.Context(), "go", "list", "-deps", "-export", "-f", "{{.ImportPath}} {{.Export}}", facade, modelSchemaPath)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	paths := map[string]string{}
	for line := range strings.SplitSeq(string(out), "\n") {
		name, path, ok := strings.Cut(line, " ")
		if ok {
			paths[name] = path
		}
		if name != "" && name != facade && name != modelSchemaPath && !isStdlibImport(name) {
			t.Errorf("unexpected schema dependency %s", name)
		}
	}
	imp := importer.ForCompiler(token.NewFileSet(), "gc", func(path string) (io.ReadCloser, error) {
		return os.Open(paths[path])
	})
	scope := func(path string) *types.Scope {
		pkg, err := imp.Import(path)
		if err != nil {
			t.Fatal(err)
		}
		return pkg.Scope()
	}
	canonical, compat := scope(modelSchemaPath), scope(facade)
	for _, name := range canonical.Names() {
		want, got := canonical.Lookup(name), compat.Lookup(name)
		if !want.Exported() {
			continue
		}
		if got == nil || !types.Identical(want.Type(), got.Type()) {
			t.Errorf("incompatible export %s: got %v, want %v", name, got, want)
			continue
		}
		switch original := want.(type) {
		case *types.Const:
			if v, ok := got.(*types.Const); !ok || v.Val().ExactString() != original.Val().ExactString() {
				t.Errorf("constant drift: %s", name)
			}
		case *types.TypeName:
			if v, ok := got.(*types.TypeName); !ok || !v.IsAlias() {
				t.Errorf("%s must remain an alias", name)
			}
		case *types.Func, *types.Var:
			// Historical function exports are assignable variables.
			if _, ok := got.(*types.Var); !ok {
				t.Errorf("%s must remain assignable", name)
			}
		}
	}
}

func TestModelImports(t *testing.T) {
	const model = "github.com/vogo/largemodel/model"
	for pkg, imports := range productionPackages(t, repoRoot(t)) {
		for path := range imports {
			switch path {
			case modelSchemaPath:
				continue
			case modulePath + "/schema":
				t.Errorf("%s must use %s", pkg, modelSchemaPath)
			case model:
				switch pkg {
				case modulePath + "/agent/routeragent", modulePath + "/agent/taskagent", modulePath + "/eval", modulePath + "/session/tree":
					continue
				}
				t.Errorf("unexpected model caller %s", pkg)
			case model + "/middleware/contexteditor":
				if pkg != modulePath+"/agent/taskagent" {
					t.Errorf("unexpected context editor dependency in %s", pkg)
				}
			default:
				if strings.HasPrefix(path, "github.com/vogo/largemodel/") {
					t.Errorf("%s imports model implementation %s", pkg, path)
				}
			}
		}
	}
}
