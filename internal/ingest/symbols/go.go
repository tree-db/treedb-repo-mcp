package symbols

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
)

func extractGo(path string, src []byte) ([]Symbol, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, src, 0)
	if file == nil {
		return nil, err
	}
	baseOffset := fset.File(file.Pos()).Base()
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
		return string(src[s:e])
	}

	var out []Symbol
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
			if d.Recv != nil && len(d.Recv.List) > 0 {
				if recvType := goReceiverTypeName(d.Recv.List[0].Type); recvType != "" {
					kind = "method"
					qual = recvType + "." + d.Name.Name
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
	return out, err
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
