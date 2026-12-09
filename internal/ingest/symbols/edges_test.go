package symbols

import "testing"

func TestExtractWithEdges_GoCallsAndImports(t *testing.T) {
	src := []byte(`package demo

import (
	"fmt"
	"github.com/example/pkg/db"
)

type Store struct{}

func (s *Store) Open() error {
	return s.initStorage()
}

func (s *Store) initStorage() error {
	_ = len("noise")
	db.Connect()
	fmt.Println("ready")
	return nil
}

func Boot() error {
	st := &Store{}
	return st.Open()
}
`)
	syms, edges, err := ExtractWithEdges("go", "internal/demo/store.go", src)
	if err != nil {
		t.Fatalf("ExtractWithEdges: %v", err)
	}
	if len(syms) < 4 {
		t.Fatalf("expected >=4 symbols, got %d", len(syms))
	}

	hasEdge := func(callerQual, calleeQual, kind string) bool {
		for _, e := range edges {
			if e.CallerQualifiedName == callerQual && e.CalleeQualifiedName == calleeQual && e.Kind == kind {
				return true
			}
		}
		return false
	}

	if !hasEdge("Store.Open", "Store.initStorage", "calls") {
		t.Fatalf("missing receiver-resolved call Store.Open -> Store.initStorage; got %+v", edges)
	}
	if !hasEdge("Store.initStorage", "db.Connect", "calls") {
		t.Fatalf("missing call Store.initStorage -> db.Connect; got %+v", edges)
	}
	if !hasEdge("Boot", "st.Open", "calls") {
		t.Fatalf("missing call Boot -> st.Open; got %+v", edges)
	}
	if !hasEdge("internal/demo/store.go", "github.com/example/pkg/db", "imports") {
		t.Fatalf("missing import edge for github.com/example/pkg/db; got %+v", edges)
	}
	for _, e := range edges {
		if e.CalleeName == "len" {
			t.Fatalf("expected Go builtin len() to be filtered out, got %+v", e)
		}
	}
}

func TestReleaseIdlePoolsReinitializesLazily(t *testing.T) {
	src := []byte("def helper():\n    return 1\n\ndef run():\n    return helper()\n")
	syms1, edges1, err := ExtractWithEdges("python", "app/mod.py", src)
	if err != nil || len(syms1) < 2 || len(edges1) == 0 {
		t.Fatalf("initial ExtractWithEdges failed: syms=%d edges=%d err=%v", len(syms1), len(edges1), err)
	}
	ReleaseIdlePools()
	syms2, edges2, err := ExtractWithEdges("python", "app/mod.py", src)
	if err != nil || len(syms2) != len(syms1) || len(edges2) != len(edges1) {
		t.Fatalf("post-release ExtractWithEdges mismatch: syms=%d/%d edges=%d/%d err=%v", len(syms2), len(syms1), len(edges2), len(edges1), err)
	}
}

func TestExtractWithEdges_TreeSitterMultiLang(t *testing.T) {
	cases := []struct {
		lang       string
		path       string
		src        string
		wantCaller string
		wantCallee string
	}{
		{
			lang: "python",
			path: "app/service.py",
			src: `import os
def helper():
    return 1

def run_job():
    return helper()
`,
			wantCaller: "run_job",
			wantCallee: "helper",
		},
		{
			lang: "typescript",
			path: "src/api.ts",
			src: `import { db } from "./db";
export function fetchUser(id: string) {
  return db.query(id);
}
export function handleRequest(id: string) {
  return fetchUser(id);
}
`,
			wantCaller: "handleRequest",
			wantCallee: "fetchUser",
		},
		{
			lang: "rust",
			path: "src/lib.rs",
			src: `use std::fs;
fn compute() -> i32 { 42 }
pub fn entry() -> i32 {
    compute()
}
`,
			wantCaller: "entry",
			wantCallee: "compute",
		},
		{
			lang: "c",
			path: "src/core.c",
			src: `#include "core.h"
static int leaf(void) { return 1; }
int dispatch(void) { return leaf(); }
`,
			wantCaller: "dispatch",
			wantCallee: "leaf",
		},
	}

	for _, tc := range cases {
		t.Run(tc.lang, func(t *testing.T) {
			_, edges, err := ExtractWithEdges(tc.lang, tc.path, []byte(tc.src))
			if err != nil {
				t.Fatalf("ExtractWithEdges(%s): %v", tc.lang, err)
			}
			found := false
			for _, e := range edges {
				if e.Kind == "calls" && e.CallerName == tc.wantCaller && e.CalleeName == tc.wantCallee {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("%s: expected call edge %s -> %s, got %+v", tc.lang, tc.wantCaller, tc.wantCallee, edges)
			}
		})
	}
}

func TestExtractWithEdges_TypeScriptValuePassedClasses(t *testing.T) {
	src := []byte(`import { UseGuards, Module, Controller, Get } from "@nestjs/common";
import { AuthGuard, RolesGuard, AdminGuard } from "./guards";
import type { TypeOnlyGuard, TypeOnlyReturn, TypeArgOnly, CastOnlyType, BaseIface } from "./types";

export const APP_GUARD = "APP_GUARD";
export const AUTH_PROVIDERS = [AuthGuard, { provide: APP_GUARD, useClass: RolesGuard }];

@Controller("users")
@UseGuards(AuthGuard)
export class UsersController {
  @Get("me")
  @UseGuards(AdminGuard, RolesGuard)
  getProfile(moduleRef: any, authGuard: TypeOnlyGuard): TypeOnlyReturn {
    const token = "auth";
    const resolved = moduleRef.resolve(AuthGuard);
    const typed = moduleRef.resolve<TypeArgOnly>(token);
    const ns = moduleRef.resolve(guards.NamespacedGuard);
    const cast = (resolved as CastOnlyType);
    handle(authGuard, APP_GUARD, String, Error, Promise, Map, Object, { PropKeyOnly: 123 }, "StringLiteralOnly");
    return typed ?? cast ?? ns;
  }
}

@Module({
  controllers: [UsersController],
  providers: [AuthGuard, { provide: APP_GUARD, useClass: AdminGuard }],
})
export class AppModule {}

export class SubAuthGuard extends AuthGuard {}

export interface MyIface extends BaseIface {
  guard: TypeOnlyGuard;
}

@BareDecorator
export class DecoratedService {}
`)

	_, edges, err := ExtractWithEdges("typescript", "src/users.controller.ts", src)
	if err != nil {
		t.Fatalf("ExtractWithEdges(typescript): %v", err)
	}

	hasCall := func(callerQual, calleeName string) bool {
		for _, e := range edges {
			if e.Kind == "calls" && e.CallerQualifiedName == callerQual && e.CalleeName == calleeName {
				return true
			}
		}
		return false
	}
	hasAnyCallee := func(calleeName string) bool {
		for _, e := range edges {
			if e.Kind == "calls" && e.CalleeName == calleeName {
				return true
			}
		}
		return false
	}

	// Positive cases: decorator args, DI lookups, provider arrays/objects, extends, bare decorator, namespaced value.
	wantCalls := []struct {
		callerQual string
		calleeName string
	}{
		{"UsersController", "AuthGuard"},
		{"UsersController.getProfile", "AdminGuard"},
		{"UsersController.getProfile", "RolesGuard"},
		{"UsersController.getProfile", "AuthGuard"},
		{"UsersController.getProfile", "NamespacedGuard"},
		{"AppModule", "UsersController"},
		{"AppModule", "AuthGuard"},
		{"AppModule", "AdminGuard"},
		{"SubAuthGuard", "AuthGuard"},
		{"DecoratedService", "BareDecorator"},
		{"src/users.controller.ts", "AuthGuard"},
		{"src/users.controller.ts", "RolesGuard"},
	}
	for _, w := range wantCalls {
		if !hasCall(w.callerQual, w.calleeName) {
			t.Errorf("missing expected call edge %s -> %s; edges=%+v", w.callerQual, w.calleeName, edges)
		}
	}

	// Verify qualified name on namespaced class reference.
	foundNamespaced := false
	for _, e := range edges {
		if e.Kind == "calls" && e.CalleeName == "NamespacedGuard" && e.CalleeQualifiedName == "guards.NamespacedGuard" {
			foundNamespaced = true
			break
		}
	}
	if !foundNamespaced {
		t.Errorf("expected qualified callee guards.NamespacedGuard, got edges=%+v", edges)
	}

	// Negative / no-false-positive cases: locals, ALL_CAPS constants, builtins, type-only positions, object keys, strings.
	for _, forbidden := range []string{
		"authGuard",
		"token",
		"APP_GUARD",
		"String",
		"Error",
		"Promise",
		"Map",
		"Object",
		"TypeOnlyGuard",
		"TypeOnlyReturn",
		"TypeArgOnly",
		"CastOnlyType",
		"BaseIface",
		"PropKeyOnly",
		"StringLiteralOnly",
	} {
		if hasAnyCallee(forbidden) {
			t.Errorf("unexpected false-positive call edge for %q; edges=%+v", forbidden, edges)
		}
	}
}

func TestExtractWithEdges_TypeScriptSingleLineClassPrefersMethodCaller(t *testing.T) {
	src := []byte(`export class Worker { run() { doWork(); } }
`)
	_, edges, err := ExtractWithEdges("typescript", "src/worker.ts", src)
	if err != nil {
		t.Fatalf("ExtractWithEdges(typescript): %v", err)
	}
	for _, e := range edges {
		if e.Kind == "calls" && e.CalleeName == "doWork" {
			if e.CallerQualifiedName != "Worker.run" || e.CallerKind != "method" {
				t.Fatalf("expected single-line class call to attribute to method Worker.run, got caller=%q kind=%q", e.CallerQualifiedName, e.CallerKind)
			}
			return
		}
	}
	t.Fatalf("missing expected call edge Worker.run -> doWork; edges=%+v", edges)
}

func TestExtractWithEdges_TypeScriptDecoratorSeparatedByComment(t *testing.T) {
	src := []byte(`import { UseGuards } from "@nestjs/common";
import { AuthGuard, AdminGuard } from "./guards";

@UseGuards(AuthGuard)
// guard comment between decorator and class
export class UsersController {
  @UseGuards(AdminGuard)
  /* comment between decorator and method */
  getProfile() {
    return true;
  }
}
`)
	_, edges, err := ExtractWithEdges("typescript", "src/users.controller.ts", src)
	if err != nil {
		t.Fatalf("ExtractWithEdges(typescript): %v", err)
	}
	hasCall := func(callerQual, callerKind, calleeName string) bool {
		for _, e := range edges {
			if e.Kind == "calls" && e.CallerQualifiedName == callerQual && e.CallerKind == callerKind && e.CalleeName == calleeName {
				return true
			}
		}
		return false
	}
	if !hasCall("UsersController", "class", "AuthGuard") {
		t.Errorf("expected comment-separated class decorator to attribute to UsersController; edges=%+v", edges)
	}
	if !hasCall("UsersController.getProfile", "method", "AdminGuard") {
		t.Errorf("expected comment-separated method decorator to attribute to UsersController.getProfile; edges=%+v", edges)
	}
}

func TestExtractWithEdges_TypeScriptSingleLineClassExtendsAndDecorator(t *testing.T) {
	src := []byte(`export class AdminGuard extends AuthGuard { canActivate() { return check(); } }
@UseGuards(RolesGuard) class LocalGuard extends BaseGuard { canActivate() {} }
@UseGuards(AuditGuard) export class ExportedGuard { canActivate() {} }
`)
	_, edges, err := ExtractWithEdges("typescript", "src/single_line.ts", src)
	if err != nil {
		t.Fatalf("ExtractWithEdges(typescript): %v", err)
	}
	hasCall := func(callerQual, callerKind, calleeName string) bool {
		for _, e := range edges {
			if e.Kind == "calls" && e.CallerQualifiedName == callerQual && e.CallerKind == callerKind && e.CalleeName == calleeName {
				return true
			}
		}
		return false
	}
	if !hasCall("AdminGuard", "class", "AuthGuard") {
		t.Errorf("expected single-line extends edge AdminGuard -> AuthGuard (class); edges=%+v", edges)
	}
	if hasCall("AdminGuard.canActivate", "method", "AuthGuard") {
		t.Errorf("extends edge must not attribute to method AdminGuard.canActivate; edges=%+v", edges)
	}
	if !hasCall("AdminGuard.canActivate", "method", "check") {
		t.Errorf("expected body call AdminGuard.canActivate -> check (method); edges=%+v", edges)
	}
	if !hasCall("LocalGuard", "class", "RolesGuard") || !hasCall("LocalGuard", "class", "BaseGuard") {
		t.Errorf("expected single-line non-exported class decorator & extends to attribute to LocalGuard (class); edges=%+v", edges)
	}
	if !hasCall("ExportedGuard", "class", "AuditGuard") {
		t.Errorf("expected single-line exported class decorator to attribute to ExportedGuard (class); edges=%+v", edges)
	}
}
