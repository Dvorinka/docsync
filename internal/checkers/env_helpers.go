package checkers

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

type helperEnvRef struct {
	Key  string
	File string
	Line int
}

type helperScanFile struct {
	Rel  string
	Abs  string
	Lang string
}

type parsedGoFile struct {
	rel     string
	pkgDir  string
	pkgName string
	file    *ast.File
}

type goParam struct {
	idx   int
	isStr bool
}

var helperEnvKeyRe = regexp.MustCompile(`^[A-Z][A-Z0-9_]+$`)

func scanEnvHelperRefs(goFiles []helperScanFile, otherFiles []helperScanFile, envHelpers []string) []helperEnvRef {
	var out []helperEnvRef
	if len(goFiles) > 0 {
		out = append(out, scanGoASTEnvHelpers(goFiles, envHelpers)...)
	}
	if len(envHelpers) > 0 && len(otherFiles) > 0 {
		out = append(out, scanOtherEnvHelpers(otherFiles, envHelpers)...)
	}
	return out
}

func scanGoASTEnvHelpers(goFiles []helperScanFile, envHelpers []string) []helperEnvRef {
	fset := token.NewFileSet()
	var parsed []parsedGoFile
	for _, gf := range goFiles {
		af, err := parser.ParseFile(fset, gf.Abs, nil, 0)
		if err != nil || af == nil {
			continue
		}
		pkgName := ""
		if af.Name != nil {
			pkgName = af.Name.Name
		}
		parsed = append(parsed, parsedGoFile{
			rel:     gf.Rel,
			pkgDir:  filepath.ToSlash(filepath.Dir(gf.Rel)),
			pkgName: pkgName,
			file:    af,
		})
	}
	if len(parsed) == 0 {
		return nil
	}

	localHelpers := map[string]map[string]map[int]bool{}
	exportedHelpers := map[string]map[string]map[int]bool{}
	addHelper := func(pkgDir, pkgName, fnName string, idx int, exported bool) bool {
		changed := false
		if localHelpers[pkgDir] == nil {
			localHelpers[pkgDir] = map[string]map[int]bool{}
		}
		if localHelpers[pkgDir][fnName] == nil {
			localHelpers[pkgDir][fnName] = map[int]bool{}
		}
		if !localHelpers[pkgDir][fnName][idx] {
			localHelpers[pkgDir][fnName][idx] = true
			changed = true
		}
		if exported && pkgName != "" {
			if exportedHelpers[pkgName] == nil {
				exportedHelpers[pkgName] = map[string]map[int]bool{}
			}
			if exportedHelpers[pkgName][fnName] == nil {
				exportedHelpers[pkgName][fnName] = map[int]bool{}
			}
			if !exportedHelpers[pkgName][fnName][idx] {
				exportedHelpers[pkgName][fnName][idx] = true
				changed = true
			}
		}
		return changed
	}

	for pass := 0; pass < 4; pass++ {
		changed := false
		for _, pf := range parsed {
			for _, decl := range pf.file.Decls {
				fd, ok := decl.(*ast.FuncDecl)
				if !ok || fd.Body == nil || fd.Name == nil || fd.Type == nil || fd.Type.Params == nil {
					continue
				}
				params := extractGoParams(fd.Type.Params)
				if len(params) == 0 {
					continue
				}
				exported := fd.Recv == nil && ast.IsExported(fd.Name.Name)
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					targets := directOrKnownTargets(call, pf.pkgDir, localHelpers, exportedHelpers)
					for tIdx := range targets {
						if tIdx < 0 || tIdx >= len(call.Args) {
							continue
						}
						id, ok := call.Args[tIdx].(*ast.Ident)
						if !ok {
							continue
						}
						if p, ok := params[id.Name]; ok && p.isStr {
							if addHelper(pf.pkgDir, pf.pkgName, fd.Name.Name, p.idx, exported) {
								changed = true
							}
						}
					}
					return true
				})
			}
		}
		if !changed {
			break
		}
	}

	bareHelpers := map[string]bool{}
	qualHelpers := map[string]bool{}
	for _, h := range envHelpers {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		if strings.Contains(h, ".") {
			qualHelpers[h] = true
		} else {
			bareHelpers[h] = true
		}
	}

	var refs []helperEnvRef
	for _, pf := range parsed {
		ast.Inspect(pf.file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			indices := map[int]bool{}
			switch fn := call.Fun.(type) {
			case *ast.Ident:
				for idx := range localHelpers[pf.pkgDir][fn.Name] {
					indices[idx] = true
				}
				if bareHelpers[fn.Name] {
					indices[0] = true
				}
			case *ast.SelectorExpr:
				for idx := range localHelpers[pf.pkgDir][fn.Sel.Name] {
					indices[idx] = true
				}
				if x, ok := fn.X.(*ast.Ident); ok {
					for idx := range exportedHelpers[x.Name][fn.Sel.Name] {
						indices[idx] = true
					}
					if qualHelpers[x.Name+"."+fn.Sel.Name] {
						indices[0] = true
					}
				}
			}
			for pIdx := range indices {
				if pIdx < 0 || pIdx >= len(call.Args) {
					continue
				}
				lit, ok := call.Args[pIdx].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				key, err := strconv.Unquote(lit.Value)
				if err != nil || !helperEnvKeyRe.MatchString(key) {
					continue
				}
				refs = append(refs, helperEnvRef{
					Key:  key,
					File: pf.rel,
					Line: fset.Position(lit.Pos()).Line,
				})
			}
			return true
		})
	}
	return refs
}

func extractGoParams(fl *ast.FieldList) map[string]goParam {
	params := map[string]goParam{}
	idx := 0
	for _, f := range fl.List {
		id, ok := f.Type.(*ast.Ident)
		isStr := ok && id.Name == "string"
		if len(f.Names) == 0 {
			idx++
			continue
		}
		for _, name := range f.Names {
			params[name.Name] = goParam{idx: idx, isStr: isStr}
			idx++
		}
	}
	return params
}

func directOrKnownTargets(
	call *ast.CallExpr,
	pkgDir string,
	localHelpers map[string]map[string]map[int]bool,
	exportedHelpers map[string]map[string]map[int]bool,
) map[int]bool {
	switch fn := call.Fun.(type) {
	case *ast.Ident:
		return localHelpers[pkgDir][fn.Name]
	case *ast.SelectorExpr:
		if x, ok := fn.X.(*ast.Ident); ok {
			if (x.Name == "os" && (fn.Sel.Name == "Getenv" || fn.Sel.Name == "LookupEnv")) ||
				(x.Name == "syscall" && fn.Sel.Name == "Getenv") {
				return map[int]bool{0: true}
			}
			if exp := exportedHelpers[x.Name][fn.Sel.Name]; len(exp) > 0 {
				return exp
			}
		}
		return localHelpers[pkgDir][fn.Sel.Name]
	}
	return nil
}

func scanOtherEnvHelpers(otherFiles []helperScanFile, envHelpers []string) []helperEnvRef {
	var patterns []*regexp.Regexp
	for _, h := range envHelpers {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		patterns = append(patterns, regexp.MustCompile(`\b`+regexp.QuoteMeta(h)+`\s*\(\s*["'`+"`"+`]([A-Z][A-Z0-9_]+)["'`+"`"+`]`))
	}
	if len(patterns) == 0 {
		return nil
	}
	var refs []helperEnvRef
	for _, sf := range otherFiles {
		if sf.Lang != "typescript" {
			continue
		}
		scanFileLines(sf.Abs, func(n int, line string) {
			for _, re := range patterns {
				for _, m := range re.FindAllStringSubmatch(line, -1) {
					refs = append(refs, helperEnvRef{Key: m[1], File: sf.Rel, Line: n})
				}
			}
		})
	}
	return refs
}
