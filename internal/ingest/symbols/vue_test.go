package symbols

import (
	"strings"
	"testing"
)

func TestSupportedLang_Vue(t *testing.T) {
	if !SupportedLang("vue", "src/Example.vue") {
		t.Fatal("expected SupportedLang to return true for lang=vue")
	}
	if !SupportedLang("", "src/Example.vue") {
		t.Fatal("expected SupportedLang to return true for .vue extension")
	}
	if !SupportedLang("", "src/EXAMPLE.VUE") {
		t.Fatal("expected SupportedLang to return true for uppercase .VUE extension")
	}
}

func TestExtract_Vue_ScriptSetupTSAndLineOffsets(t *testing.T) {
	// Line numbers are annotated on the left for exact verification.
	src := strings.Join([]string{
		`<template>`,                                       // 1
		`  <div class="example">{{ greeting }}</div>`,      // 2
		`</template>`,                                      // 3
		``,                                                 // 4
		`<script setup lang="ts">`,                         // 5
		`import { computed } from 'vue'`,                   // 6
		``,                                                 // 7
		`export interface UserProps {`,                     // 8
		`  name: string`,                                   // 9
		`}`,                                                // 10
		``,                                                 // 11
		`export type Role = 'admin' | 'member'`,            // 12
		``,                                                 // 13
		`export function formatGreeting(name: string): string {`, // 14
		`  return name.trim()`,                             // 15
		`}`,                                                // 16
		``,                                                 // 17
		`export const buildLabel = (role: Role) => {`,      // 18
		`  return formatGreeting(role)`,                    // 19
		`}`,                                                // 20
		`</script>`,                                        // 21
		``,                                                 // 22
		`<style scoped>`,                                   // 23
		`.example { color: red; }`,                         // 24
		`</style>`,                                         // 25
	}, "\n")

	syms, edges, err := ExtractWithEdges("", "src/Example.vue", []byte(src))
	if err != nil {
		t.Fatalf("ExtractWithEdges vue: %v", err)
	}

	props := findSym(t, syms, "UserProps")
	if props.Kind != "interface" || props.Lang != "vue" || props.StartLine != 8 || props.EndLine != 10 {
		t.Fatalf("unexpected UserProps: %+v", props)
	}

	role := findSym(t, syms, "Role")
	if role.Kind != "type" || role.StartLine != 12 || role.EndLine != 12 {
		t.Fatalf("unexpected Role: %+v", role)
	}

	fn := findSym(t, syms, "formatGreeting")
	if fn.Kind != "func" || !fn.IsDef || !fn.IsExported || fn.StartLine != 14 || fn.EndLine != 16 {
		t.Fatalf("unexpected formatGreeting: %+v", fn)
	}

	arrow := findSym(t, syms, "buildLabel")
	if arrow.Kind != "func" || !arrow.IsDef || !arrow.IsExported || arrow.StartLine != 18 || arrow.EndLine != 20 {
		t.Fatalf("unexpected buildLabel: %+v", arrow)
	}

	var sawImport, sawCall bool
	for _, e := range edges {
		if e.Lang != "vue" {
			t.Fatalf("expected edge lang=vue, got %+v", e)
		}
		if e.Kind == "imports" && e.CalleeQualifiedName == "vue" {
			sawImport = true
			if e.Line != 6 || e.CallerKind != "file" || e.CallerStartLine != 1 || e.CallerEndLine != 6 {
				t.Fatalf("unexpected import edge line numbers: %+v", e)
			}
		}
		if e.Kind == "calls" && e.CalleeName == "formatGreeting" {
			sawCall = true
			if e.Line != 19 || e.CallerName != "buildLabel" || e.CallerStartLine != 18 || e.CallerEndLine != 20 {
				t.Fatalf("unexpected call edge line numbers: %+v", e)
			}
		}
	}
	if !sawImport || !sawCall {
		t.Fatalf("expected import and call edges (import=%t call=%t), got %+v", sawImport, sawCall, edges)
	}
}

func TestExtract_Vue_MultipleScriptsAndDefaultJS(t *testing.T) {
	src := strings.Join([]string{
		`<script>`,                                 // 1
		`export function sharedHelper(x) {`,        // 2
		`  return x + 1`,                           // 3
		`}`,                                        // 4
		`</script>`,                                // 5
		``,                                         // 6
		`<script setup lang="ts">`,                 // 7
		`export class Controller {`,                // 8
		`  submit(id: number): boolean {`,          // 9
		`    return sharedHelper(id) > 0`,          // 10
		`  }`,                                      // 11
		`}`,                                        // 12
		`</script>`,                                // 13
	}, "\n")

	syms, err := Extract("vue", "src/Multi.vue", []byte(src))
	if err != nil {
		t.Fatalf("Extract multi-script vue: %v", err)
	}
	helper := findSym(t, syms, "sharedHelper")
	if helper.Kind != "func" || helper.StartLine != 2 || helper.EndLine != 4 {
		t.Fatalf("unexpected sharedHelper: %+v", helper)
	}
	cls := findSym(t, syms, "Controller")
	if cls.Kind != "class" || cls.StartLine != 8 || cls.EndLine != 12 {
		t.Fatalf("unexpected Controller: %+v", cls)
	}
	method := findSym(t, syms, "submit")
	if method.Kind != "method" || method.QualifiedName != "Controller.submit" || method.StartLine != 9 || method.EndLine != 11 {
		t.Fatalf("unexpected submit method: %+v", method)
	}
}

func TestExtract_Vue_LangVariationsAndInlineSameLine(t *testing.T) {
	cases := []struct {
		name      string
		src       string
		wantName  string
		wantStart int
		wantEnd   int
	}{
		{
			name:      "lang tsx",
			src:       "<template><div /></template>\n<script lang=\"tsx\">\nexport function renderTSX(x: number) { return x }\n</script>\n",
			wantName:  "renderTSX",
			wantStart: 3,
			wantEnd:   3,
		},
		{
			name:      "lang js",
			src:       "<script lang=\"js\">\nexport function runJS() {\n  return 1\n}\n</script>\n",
			wantName:  "runJS",
			wantStart: 2,
			wantEnd:   4,
		},
		{
			name:      "lang jsx",
			src:       "<script lang=\"jsx\">\nexport function renderJSX() { return null }\n</script>\n",
			wantName:  "renderJSX",
			wantStart: 2,
			wantEnd:   2,
		},
		{
			name:      "uppercase tag and single-quoted lang",
			src:       "<SCRIPT SETUP LANG='TS' data-gt=\">\">\nexport function upperAttr(): void {}\n</SCRIPT>\n",
			wantName:  "upperAttr",
			wantStart: 2,
			wantEnd:   2,
		},
		{
			name:      "unquoted lang attribute",
			src:       "<script lang=ts setup>\nexport function unquotedAttr(): void {}\n</script>\n",
			wantName:  "unquotedAttr",
			wantStart: 2,
			wantEnd:   2,
		},
		{
			name:      "same-line script opening tag",
			src:       "\n\n<script lang=\"ts\">export function sameLine() {\n  return 42\n}</script>\n",
			wantName:  "sameLine",
			wantStart: 3,
			wantEnd:   5,
		},
		{
			name:      "CRLF line endings",
			src:       "<template>\r\n  <div/>\r\n</template>\r\n<script setup lang=\"ts\">\r\nexport function crlfFn(): void {\r\n}\r\n</script>\r\n",
			wantName:  "crlfFn",
			wantStart: 5,
			wantEnd:   6,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			syms, err := Extract("", "src/Case.vue", []byte(tc.src))
			if err != nil {
				t.Fatalf("Extract: %v", err)
			}
			s := findSym(t, syms, tc.wantName)
			if s.StartLine != tc.wantStart || s.EndLine != tc.wantEnd {
				t.Fatalf("got lines %d-%d, want %d-%d (%+v)", s.StartLine, s.EndLine, tc.wantStart, tc.wantEnd, s)
			}
		})
	}
}

func TestExtract_Vue_NoScriptAndIgnoredBlocks(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{
			name: "template only",
			src:  "<template>\n  <div>Hello</div>\n</template>\n",
		},
		{
			name: "empty script block",
			src:  "<script setup lang=\"ts\">\n   \n</script>\n",
		},
		{
			name: "self-closing external script src",
			src:  "<script src=\"./external.ts\" />\n<template><div /></template>\n",
		},
		{
			name: "external script src with body",
			src:  "<script src=\"./external.ts\">export function shouldIgnore() {}</script>\n",
		},
		{
			name: "unsupported lang coffee",
			src:  "<script lang=\"coffee\">foo = -> 1</script>\n",
		},
		{
			name: "script inside HTML comment",
			src:  "<!-- <script>export function commentedOut() {}</script> -->\n<template><div /></template>\n",
		},
		{
			name: "script inside nested template",
			src:  "<template>\n  <template v-if=\"ok\">\n    <script>export function insideTemplate() {}</script>\n  </template>\n</template>\n",
		},
		{
			name: "script inside style comment",
			src:  "<style>\n/* <script>export function insideStyle() {}</script> */\n</style>\n",
		},
		{
			name: "unclosed script tag",
			src:  "<script lang=\"ts\">\nexport function unclosed() {}\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			syms, edges, err := ExtractWithEdges("", "src/Empty.vue", []byte(tc.src))
			if err != nil {
				t.Fatalf("ExtractWithEdges error: %v", err)
			}
			if len(syms) != 0 || len(edges) != 0 {
				t.Fatalf("expected no symbols/edges, got syms=%+v edges=%+v", syms, edges)
			}
		})
	}
}

func TestExtract_Vue_InterpolationComparisonAndCustomBlock(t *testing.T) {
	t.Run("interpolation unspaced less-than does not hide script", func(t *testing.T) {
		src := strings.Join([]string{
			`<template>`,                                       // 1
			`  <span>{{ count<limit }}</span>`,                 // 2
			`  <span>{{ a<b ? "{{ok}}" : "no" }}</span>`,       // 3
			`  <span>{{ /"/.test(val) && /["']/.test(x) }}</span>`, // 4
			`  <span>{{ a / b + c / d }}</span>`,               // 5
			`</template>`,                                      // 6
			`<script setup lang="ts">`,                         // 7
			`export function realFn(): number { return 1 }`,    // 8
			`</script>`,                                        // 9
		}, "\n")
		syms, err := Extract("", "src/Interp.vue", []byte(src))
		if err != nil {
			t.Fatalf("Extract: %v", err)
		}
		fn := findSym(t, syms, "realFn")
		if fn.StartLine != 8 || fn.EndLine != 8 {
			t.Fatalf("unexpected realFn: %+v", fn)
		}
	})

	t.Run("custom block body skipped before script extraction", func(t *testing.T) {
		src := strings.Join([]string{
			`<i18n>{"en":{"example":"<script>function fake() {}</script>"}}</i18n>`, // 1
			`<docs><template>unclosed inside docs</docs>`,                            // 2
			`<script setup lang="ts">`,                                               // 3
			`export function genuineFn(): void {}`,                                   // 4
			`</script>`,                                                              // 5
		}, "\n")
		syms, err := Extract("", "src/CustomBlock.vue", []byte(src))
		if err != nil {
			t.Fatalf("Extract: %v", err)
		}
		for _, s := range syms {
			if s.Name == "fake" {
				t.Fatalf("expected fake symbol inside <i18n> to be ignored, got %+v", s)
			}
		}
		fn := findSym(t, syms, "genuineFn")
		if fn.StartLine != 4 || fn.EndLine != 4 {
			t.Fatalf("unexpected genuineFn: %+v", fn)
		}
	})

	t.Run("v-pre lone braces and textarea raw text do not hide script", func(t *testing.T) {
		src := strings.Join([]string{
			`<template>`,                                       // 1
			`  <div v-pre>{{</div>`,                            // 2
			`  <textarea><template></textarea>`,                // 3
			`</template>`,                                      // 4
			`<script setup lang="ts">`,                         // 5
			`export function afterVPre(): void {}`,             // 6
			`</script>`,                                        // 7
		}, "\n")
		syms, err := Extract("", "src/VPre.vue", []byte(src))
		if err != nil {
			t.Fatalf("Extract: %v", err)
		}
		fn := findSym(t, syms, "afterVPre")
		if fn.StartLine != 6 || fn.EndLine != 6 {
			t.Fatalf("unexpected afterVPre: %+v", fn)
		}
	})

	t.Run("non-HTML template preprocessor skipped as raw text", func(t *testing.T) {
		src := strings.Join([]string{
			`<template lang="pug">`,                             // 1
			`span(v-if="count<limit") Hello`,                    // 2
			`</template>`,                                       // 3
			`<script setup lang="ts">`,                          // 4
			`export function afterPug(): void {}`,               // 5
			`</script>`,                                         // 6
		}, "\n")
		syms, err := Extract("", "src/Pug.vue", []byte(src))
		if err != nil {
			t.Fatalf("Extract: %v", err)
		}
		fn := findSym(t, syms, "afterPug")
		if fn.StartLine != 5 || fn.EndLine != 5 {
			t.Fatalf("unexpected afterPug: %+v", fn)
		}
	})
}
