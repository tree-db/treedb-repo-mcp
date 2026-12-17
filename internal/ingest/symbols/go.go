package symbols

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
)

var goNoiseCalls = map[string]struct{}{
	"len": {}, "cap": {}, "make": {}, "new": {}, "append": {}, "copy": {}, "delete": {},
	"close": {}, "panic": {}, "recover": {}, "min": {}, "max": {}, "clear": {},
	"complex": {}, "real": {}, "imag": {}, "print": {}, "println": {},
	"int": {}, "int8": {}, "int16": {}, "int32": {}, "int64": {},
	"uint": {}, "uint8": {}, "uint16": {}, "uint32": {}, "uint64": {}, "uintptr": {},
	"float32": {}, "float64": {}, "string": {}, "byte": {}, "rune": {}, "bool": {},
	"error": {}, "any": {}, "comparable": {},
}

func extractGo(path string, src []byte) ([]Symbol, error) {
	syms, _, err := extractGoWithEdges(path, src)
	return syms, err
}

func extractGoWithEdges(path string, src []byte) ([]Symbol, []Edge, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, src, 0)
	if file == nil {
		return nil, nil, err
	}
	// A failed parse can return an empty AST with no package position.
	// Keep partial trees usable whenever the parser supplied a token file.
	sourceFile := fset.File(file.Pos())
	if sourceFile == nil {
		return nil, nil, err
	}
	baseOffset := sourceFile.Base()
	const maxSliceBytes = 1024
	sliceSrc := func(start, end token.Pos) string {
		if !start.IsValid() || !end.IsValid() {
			return ""
		}
		s := int(start) - baseOffset
		e := int(end) - baseOffset
		if s < 0 {
			s = 0
		}
		if e > len(src) {
			e = len(src)
		}
		if s >= e {
			return ""
		}
		sub := src[s:e]
		if len(sub) > maxSliceBytes {
			sub = sub[:maxSliceBytes]
		}
		return string(sub)
	}
	sliceFirstLine := func(start, end token.Pos) string {
		if !start.IsValid() || !end.IsValid() {
			return ""
		}
		s := int(start) - baseOffset
		e := int(end) - baseOffset
		if s < 0 {
			s = 0
		}
		if e > len(src) {
			e = len(src)
		}
		if s >= e {
			return ""
		}
		sub := src[s:e]
		if nl := bytes.IndexByte(sub, '\n'); nl >= 0 {
			sub = sub[:nl]
		}
		if len(sub) > maxSliceBytes {
			sub = sub[:maxSliceBytes]
		}
		return string(sub)
	}

	var out []Symbol
	var edges []Edge

	fileBase := filepath.Base(path)
	for _, imp := range file.Imports {
		if imp == nil || imp.Path == nil {
			continue
		}
		impPath, unqErr := strconv.Unquote(imp.Path.Value)
		if unqErr != nil {
			impPath = strings.Trim(imp.Path.Value, `"`)
		}
		if impPath == "" {
			continue
		}
		line := fset.PositionFor(imp.Pos(), false).Line
		calleeName := impPath
		if slash := strings.LastIndexByte(impPath, '/'); slash >= 0 && slash+1 < len(impPath) {
			calleeName = impPath[slash+1:]
		}
		edges = append(edges, Edge{
			CallerName:          fileBase,
			CallerQualifiedName: path,
			CallerKind:          "file",
			CallerStartLine:     1,
			CallerEndLine:       line,
			CalleeName:          calleeName,
			CalleeQualifiedName: impPath,
			Kind:                "imports",
			Lang:                "go",
			Line:                line,
			Snippet:             "import " + imp.Path.Value,
		})
	}

	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Name == nil || d.Name.Name == "" || d.Name.Name == "_" {
				continue
			}
			startLine := fset.PositionFor(d.Pos(), false).Line
			endLine := fset.PositionFor(d.End(), false).Line
			kind := "func"
			qual := d.Name.Name
			recvIdent := ""
			recvType := ""
			if d.Recv != nil && len(d.Recv.List) > 0 {
				if rt := goReceiverTypeName(d.Recv.List[0].Type); rt != "" {
					kind = "method"
					recvType = rt
					qual = rt + "." + d.Name.Name
					if len(d.Recv.List[0].Names) > 0 && d.Recv.List[0].Names[0] != nil {
						recvIdent = d.Recv.List[0].Names[0].Name
					}
				}
			}
			sigEnd := d.End()
			if d.Body != nil && d.Body.Pos().IsValid() {
				sigEnd = d.Body.Pos()
			}
			out = append(out, Symbol{
				Name:          d.Name.Name,
				QualifiedName: qual,
				Kind:          kind,
				Lang:          "go",
				StartLine:     startLine,
				EndLine:       endLine,
				Sig:           sliceSrc(d.Pos(), sigEnd),
				IsDef:         d.Body != nil,
				IsExported:    ast.IsExported(d.Name.Name),
			})
			if d.Body != nil {
				ast.Inspect(d.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok || call == nil {
						return true
					}
					calleeName, calleeQual := goCallTarget(call.Fun, recvIdent, recvType)
					if calleeName == "" || calleeName == "_" {
						return true
					}
					if _, noise := goNoiseCalls[calleeName]; noise && calleeQual == calleeName {
						return true
					}
					line := fset.PositionFor(call.Pos(), false).Line
					edges = append(edges, Edge{
						CallerName:          d.Name.Name,
						CallerQualifiedName: qual,
						CallerKind:          kind,
						CallerStartLine:     startLine,
						CallerEndLine:       endLine,
						CalleeName:          calleeName,
						CalleeQualifiedName: calleeQual,
						Kind:                "calls",
						Lang:                "go",
						Line:                line,
						Snippet:             sliceFirstLine(call.Pos(), call.End()),
					})
					return true
				})
			}

		case *ast.GenDecl:
			switch d.Tok {
			case token.TYPE:
				for _, spec := range d.Specs {
					ts, ok := spec.(*ast.TypeSpec)
					if !ok || ts.Name == nil || ts.Name.Name == "" || ts.Name.Name == "_" {
						continue
					}
					startLine := fset.PositionFor(ts.Pos(), false).Line
					endLine := fset.PositionFor(ts.End(), false).Line
					kind := "type"
					var sig string
					var ifaceType *ast.InterfaceType
					switch t := ts.Type.(type) {
					case *ast.StructType:
						kind = "struct"
						sig = "type " + ts.Name.Name + " struct"
					case *ast.InterfaceType:
						kind = "interface"
						sig = "type " + ts.Name.Name + " interface"
						ifaceType = t
					default:
						sig = "type " + sliceSrc(ts.Pos(), ts.End())
					}
					out = append(out, Symbol{
						Name:          ts.Name.Name,
						QualifiedName: ts.Name.Name,
						Kind:          kind,
						Lang:          "go",
						StartLine:     startLine,
						EndLine:       endLine,
						Sig:           sig,
						IsDef:         true,
						IsExported:    ast.IsExported(ts.Name.Name),
					})
					if ifaceType != nil && ifaceType.Methods != nil {
						for _, field := range ifaceType.Methods.List {
							if len(field.Names) == 0 {
								continue // embedded interface or type constraint
							}
							if _, isFunc := field.Type.(*ast.FuncType); !isFunc {
								continue
							}
							mStart := fset.PositionFor(field.Pos(), false).Line
							mEnd := fset.PositionFor(field.End(), false).Line
							mSig := sliceSrc(field.Pos(), field.End())
							for _, ident := range field.Names {
								if ident == nil || ident.Name == "" || ident.Name == "_" {
									continue
								}
								out = append(out, Symbol{
									Name:          ident.Name,
									QualifiedName: ts.Name.Name + "." + ident.Name,
									Kind:          "method",
									Lang:          "go",
									StartLine:     mStart,
									EndLine:       mEnd,
									Sig:           mSig,
									IsDef:         false,
									IsExported:    ast.IsExported(ident.Name),
								})
							}
						}
					}
				}
			case token.CONST, token.VAR:
				kind := "var"
				kw := "var "
				if d.Tok == token.CONST {
					kind = "const"
					kw = "const "
				}
				for _, spec := range d.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					startLine := fset.PositionFor(vs.Pos(), false).Line
					endLine := fset.PositionFor(vs.End(), false).Line
					rawSig := kw + sliceSrc(vs.Pos(), vs.End())
					for _, ident := range vs.Names {
						if ident == nil || ident.Name == "" || ident.Name == "_" {
							continue
						}
						out = append(out, Symbol{
							Name:          ident.Name,
							QualifiedName: ident.Name,
							Kind:          kind,
							Lang:          "go",
							StartLine:     startLine,
							EndLine:       endLine,
							Sig:           rawSig,
							IsDef:         true,
							IsExported:    ast.IsExported(ident.Name),
						})
					}
				}
			}
		}
	}
	return out, edges, err
}

func goCallTarget(fun ast.Expr, recvIdent, recvType string) (name, qualified string) {
	// Unwrap generic instantiation f[T](...) or f[K, V](...)
	switch g := fun.(type) {
	case *ast.IndexExpr:
		fun = g.X
	case *ast.IndexListExpr:
		fun = g.X
	}
	switch e := fun.(type) {
	case *ast.Ident:
		return e.Name, e.Name
	case *ast.SelectorExpr:
		if e.Sel == nil {
			return "", ""
		}
		sel := e.Sel.Name
		if id, ok := e.X.(*ast.Ident); ok && id != nil {
			if recvIdent != "" && recvType != "" && id.Name == recvIdent {
				return sel, recvType + "." + sel
			}
			return sel, id.Name + "." + sel
		}
		if innerSel, ok := e.X.(*ast.SelectorExpr); ok && innerSel != nil && innerSel.Sel != nil {
			return sel, innerSel.Sel.Name + "." + sel
		}
		return sel, sel
	default:
		return "", ""
	}
}

func goReceiverTypeName(expr ast.Expr) string {
	for {
		switch e := expr.(type) {
		case *ast.StarExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		case *ast.IndexListExpr:
			expr = e.X
		case *ast.ParenExpr:
			expr = e.X
		case *ast.Ident:
			return strings.TrimSpace(e.Name)
		case *ast.SelectorExpr:
			if e.Sel != nil {
				return strings.TrimSpace(e.Sel.Name)
			}
			return ""
		default:
			return ""
		}
	}
}
