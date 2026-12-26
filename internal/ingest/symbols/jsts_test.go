package symbols

import (
	"strings"
	"testing"
)

func TestExtractWithEdges_TypeScriptFirstClassFeatures(t *testing.T) {
	src := []byte(`import { Controller, UseGuards, Get } from "@nestjs/common";
import { AuthGuard as GuardAlias, RolesGuard } from "../guards/auth.js";
import * as metrics from "../obs/metrics";
import type { UserDTO } from "../types/user";

const INTERNAL_LIMIT = 42;
export const API_VERSION = "v2";

@Controller("accounts")
@UseGuards(GuardAlias)
export class AccountsController extends GuardAlias {
  @Get("list")
  @UseGuards(RolesGuard)
  public list(dto: UserDTO) {
    metrics.record("accounts");
    this.normalize(dto);
    return super.canActivate(dto);
  }

  private normalize(dto: UserDTO) {
    return dto;
  }

  onClick = () => {
    this.normalize({} as UserDTO);
  };
}

class DelayedExport {
  run() {
    return 1;
  }
  private secret() {
    return 2;
  }
}

export { DelayedExport };

export namespace Billing {
  export function charge(amount: number) {
    return amount;
  }
}
`)

	syms, edges, err := ExtractWithEdges("typescript", "src/api/accounts.ts", src)
	if err != nil {
		t.Fatalf("ExtractWithEdges(typescript): %v", err)
	}

	byQual := make(map[string]Symbol, len(syms))
	for _, s := range syms {
		byQual[s.QualifiedName] = s
	}

	// 1. Decorated class & method preserve full ordered decorators in Sig.
	ctrl, ok := byQual["AccountsController"]
	if !ok {
		t.Fatalf("missing AccountsController symbol; syms=%+v", syms)
	}
	if !strings.Contains(ctrl.Sig, "@Controller(\"accounts\")") || !strings.Contains(ctrl.Sig, "@UseGuards(GuardAlias)") {
		t.Fatalf("expected full decorators in class Sig, got %q", ctrl.Sig)
	}
	listMethod, ok := byQual["AccountsController.list"]
	if !ok {
		t.Fatalf("missing AccountsController.list symbol; syms=%+v", syms)
	}
	if !strings.Contains(listMethod.Sig, "@Get(\"list\")") || !strings.Contains(listMethod.Sig, "@UseGuards(RolesGuard)") {
		t.Fatalf("expected full decorators in method Sig, got %q", listMethod.Sig)
	}
	if !listMethod.IsExported {
		t.Fatalf("expected public method AccountsController.list to be exported")
	}

	// 2. Private TS method is not exported; class arrow field is emitted as method.
	normMethod, ok := byQual["AccountsController.normalize"]
	if !ok {
		t.Fatalf("missing AccountsController.normalize")
	}
	if normMethod.IsExported {
		t.Fatalf("expected private method AccountsController.normalize to have IsExported=false")
	}
	onClick, ok := byQual["AccountsController.onClick"]
	if !ok || onClick.Kind != "method" {
		t.Fatalf("expected class arrow field AccountsController.onClick as kind=method, got %+v", onClick)
	}

	// 3. Constants & post-declaration export propagation (`export { DelayedExport }`).
	if c, ok := byQual["INTERNAL_LIMIT"]; !ok || c.Kind != "const" || c.IsExported {
		t.Fatalf("expected unexported UPPER_SNAKE const INTERNAL_LIMIT, got %+v", c)
	}
	if c, ok := byQual["API_VERSION"]; !ok || c.Kind != "const" || !c.IsExported {
		t.Fatalf("expected exported const API_VERSION, got %+v", c)
	}
	if d, ok := byQual["DelayedExport"]; !ok || !d.IsExported {
		t.Fatalf("expected DelayedExport to be marked exported via export clause, got %+v", d)
	}
	if dm, ok := byQual["DelayedExport.run"]; !ok || !dm.IsExported {
		t.Fatalf("expected DelayedExport.run to inherit export status, got %+v", dm)
	}
	if ds, ok := byQual["DelayedExport.secret"]; !ok || ds.IsExported {
		t.Fatalf("expected DelayedExport.secret to remain unexported, got %+v", ds)
	}
	if bf, ok := byQual["Billing.charge"]; !ok || bf.Kind != "func" || !bf.IsExported {
		t.Fatalf("expected namespace function Billing.charge, got %+v", bf)
	}

	// 4. Relative import resolution (`../guards/auth.js` -> `src/guards/auth`).
	hasEdge := func(kind, callerQual, calleeName, calleeQual string) bool {
		for _, e := range edges {
			if e.Kind == kind && e.CallerQualifiedName == callerQual && e.CalleeName == calleeName &&
				(calleeQual == "" || e.CalleeQualifiedName == calleeQual) {
				return true
			}
		}
		return false
	}
	if !hasEdge("imports", "src/api/accounts.ts", "auth", "src/guards/auth") {
		t.Fatalf("missing resolved relative import src/guards/auth; edges=%+v", edges)
	}
	if !hasEdge("imports", "src/api/accounts.ts", "metrics", "src/obs/metrics") {
		t.Fatalf("missing resolved relative import src/obs/metrics; edges=%+v", edges)
	}

	// 5. Alias resolution, namespace resolution, this., super., and extends resolution.
	wantCalls := []struct {
		caller string
		name   string
		qual   string
	}{
		{"AccountsController", "AuthGuard", "src/guards/auth.AuthGuard"},
		{"AccountsController.list", "record", "src/obs/metrics.record"},
		{"AccountsController.list", "normalize", "AccountsController.normalize"},
		{"AccountsController.list", "canActivate", "AuthGuard.canActivate"},
		{"AccountsController.onClick", "normalize", "AccountsController.normalize"},
	}
	for _, w := range wantCalls {
		if !hasEdge("calls", w.caller, w.name, w.qual) {
			t.Errorf("missing call edge %s -> %s (%s); edges=%+v", w.caller, w.name, w.qual, edges)
		}
	}
}

func TestExtractWithEdges_TSXComponentsAndBarrelReexports(t *testing.T) {
	tsxSrc := []byte(`import React from "react";
import { Modal as AppModal } from "./components/Modal";
import { UserCard } from "./components/UserCard";

export function DashboardPage() {
  return (
    <div className="wrap">
      <UserCard />
      <AppModal.Header title="Hi" />
    </div>
  );
}
`)
	syms, edges, err := ExtractWithEdges("typescript", "src/pages/DashboardPage.tsx", tsxSrc)
	if err != nil {
		t.Fatalf("ExtractWithEdges(tsx): %v", err)
	}
	if len(syms) == 0 || syms[0].Name != "DashboardPage" || syms[0].Lang != "typescript" {
		t.Fatalf("expected DashboardPage (lang=typescript), got %+v", syms)
	}
	hasCall := func(caller, callee, qual string) bool {
		for _, e := range edges {
			if e.Kind == "calls" && e.CallerQualifiedName == caller && e.CalleeName == callee && (qual == "" || e.CalleeQualifiedName == qual) {
				return true
			}
		}
		return false
	}
	if !hasCall("DashboardPage", "UserCard", "src/pages/components/UserCard.UserCard") {
		t.Fatalf("missing JSX component edge DashboardPage -> UserCard; edges=%+v", edges)
	}
	if !hasCall("DashboardPage", "Header", "Modal.Header") {
		t.Fatalf("missing aliased JSX member edge DashboardPage -> Modal.Header; edges=%+v", edges)
	}
	for _, e := range edges {
		if e.Kind == "calls" && e.CalleeName == "div" {
			t.Fatalf("HTML tag <div> must not emit a call edge: %+v", e)
		}
	}

	barrelSrc := []byte(`export { AuthGuard, RolesGuard as AdminRolesGuard } from "./guards/auth";
export type { GuardConfig } from "./guards/types";
export * from "./utils/helpers";
`)
	_, barrelEdges, err := ExtractWithEdges("typescript", "src/index.ts", barrelSrc)
	if err != nil {
		t.Fatalf("ExtractWithEdges(barrel): %v", err)
	}
	hasBarrel := func(kind, callee, qual string) bool {
		for _, e := range barrelEdges {
			if e.Kind == kind && e.CalleeName == callee && (qual == "" || e.CalleeQualifiedName == qual) {
				return true
			}
		}
		return false
	}
	if !hasBarrel("imports", "auth", "src/guards/auth") || !hasBarrel("imports", "helpers", "src/utils/helpers") {
		t.Fatalf("expected resolved barrel imports; edges=%+v", barrelEdges)
	}
	if !hasBarrel("calls", "AuthGuard", "src/guards/auth.AuthGuard") || !hasBarrel("calls", "RolesGuard", "src/guards/auth.RolesGuard") {
		t.Fatalf("expected barrel re-export reference edges for AuthGuard & RolesGuard; edges=%+v", barrelEdges)
	}
	if hasBarrel("calls", "GuardConfig", "") {
		t.Fatalf("type-only re-export GuardConfig must not emit runtime call edge; edges=%+v", barrelEdges)
	}
}

func TestExtractWithEdges_JavaScriptCommonJSLexicalScopeAndMTS(t *testing.T) {
	src := []byte(`const { fetchUser: loadUser } = require("./users");

function first() {
  const { runJob: exec } = require("./jobs");
  return exec();
}

function second() {
  return exec();
}

function entry() {
  const lazy = import("./lazy");
  return loadUser() || lazy;
}
`)
	_, edges, err := ExtractWithEdges("javascript", "lib/main.cjs", src)
	if err != nil {
		t.Fatalf("ExtractWithEdges(js): %v", err)
	}
	hasCall := func(caller, callee, qual string) bool {
		for _, e := range edges {
			if e.Kind == "calls" && e.CallerQualifiedName == caller && e.CalleeName == callee && (qual == "" || e.CalleeQualifiedName == qual) {
				return true
			}
		}
		return false
	}
	if !hasCall("first", "runJob", "lib/jobs.runJob") {
		t.Fatalf("expected function-local require alias in first(); edges=%+v", edges)
	}
	// Sibling function second() must NOT inherit first()'s local require alias.
	if hasCall("second", "runJob", "") {
		t.Fatalf("local require alias leaked from first() into second(); edges=%+v", edges)
	}
	if !hasCall("second", "exec", "exec") {
		t.Fatalf("expected second() -> exec unaliased; edges=%+v", edges)
	}
	if !hasCall("entry", "fetchUser", "lib/users.fetchUser") {
		t.Fatalf("expected top-level require alias entry() -> fetchUser; edges=%+v", edges)
	}
	foundLazy := false
	for _, e := range edges {
		if e.Kind == "imports" && e.CalleeQualifiedName == "lib/lazy" {
			foundLazy = true
		}
	}
	if !foundLazy {
		t.Fatalf("expected dynamic import edge lib/lazy; edges=%+v", edges)
	}

	// Verify .mts / .cts extension normalization and version bump.
	if got := normalizeLang("", "src/server.mts"); got != "typescript" {
		t.Fatalf("normalizeLang(.mts) = %q, want typescript", got)
	}
	if got := normalizeLang("", "src/server.cts"); got != "typescript" {
		t.Fatalf("normalizeLang(.cts) = %q, want typescript", got)
	}
	if got := SymbolsVersionForLang("typescript", "a.ts"); got != jstsSymbolsVersion {
		t.Fatalf("SymbolsVersionForLang(ts) = %q, want %q", got, jstsSymbolsVersion)
	}
	if got := EdgesVersionForLang("vue", "App.vue"); got != jstsEdgesVersion {
		t.Fatalf("EdgesVersionForLang(vue) = %q, want %q", got, jstsEdgesVersion)
	}
}

func TestExtractWithEdges_JSClassHeritageFieldsAndReceiverCompatibility(t *testing.T) {
	// Verify JavaScript grammar class_heritage + field_definition + chained this.field.method()
	// + namespace Class.method receiver compatibility.
	jsSrc := []byte(`import * as auth from "./auth";
import { BaseService } from "./base";

export class UserService extends BaseService {
  onInit = () => {
    this.repo.save();
    return super.start();
  };

  check() {
    return auth.AuthService.verify();
  }
}
`)
	syms, edges, err := ExtractWithEdges("javascript", "src/user.js", jsSrc)
	if err != nil {
		t.Fatalf("ExtractWithEdges(js): %v", err)
	}
	foundOnInit := false
	for _, s := range syms {
		if s.QualifiedName == "UserService.onInit" && s.Kind == "method" {
			foundOnInit = true
		}
	}
	if !foundOnInit {
		t.Fatalf("expected JS class arrow field UserService.onInit as kind=method; syms=%+v", syms)
	}
	hasCall := func(caller, callee, qual string) bool {
		for _, e := range edges {
			if e.Kind == "calls" && e.CallerQualifiedName == caller && e.CalleeName == callee && (qual == "" || e.CalleeQualifiedName == qual) {
				return true
			}
		}
		return false
	}
	if !hasCall("UserService", "BaseService", "src/base.BaseService") {
		t.Fatalf("expected JS class_heritage edge UserService -> BaseService; edges=%+v", edges)
	}
	if !hasCall("UserService.onInit", "start", "BaseService.start") {
		t.Fatalf("expected JS super.start() -> BaseService.start; edges=%+v", edges)
	}
	if !hasCall("UserService.onInit", "save", "this.repo.save") {
		t.Fatalf("chained this.repo.save() must not be rewritten as UserService.repo.save; edges=%+v", edges)
	}
	if !hasCall("UserService.check", "verify", "AuthService.verify") {
		t.Fatalf("namespace class call auth.AuthService.verify() must keep receiver-compatible AuthService.verify; edges=%+v", edges)
	}

	// Verify Vue <script lang="tsx"> parses JSX component tags cleanly.
	vueTSX := []byte(`<script lang="tsx">
import { Badge } from "./Badge";
export function renderBadge() {
  return <Badge />;
}
</script>
`)
	_, vueEdges, err := ExtractWithEdges("vue", "src/App.vue", vueTSX)
	if err != nil {
		t.Fatalf("ExtractWithEdges(vue tsx): %v", err)
	}
	foundBadge := false
	for _, e := range vueEdges {
		if e.Kind == "calls" && e.CallerQualifiedName == "renderBadge" && e.CalleeName == "Badge" {
			foundBadge = true
		}
	}
	if !foundBadge {
		t.Fatalf("expected Vue <script lang=tsx> JSX edge renderBadge -> Badge; edges=%+v", vueEdges)
	}
}

func TestExtractWithEdges_JSTSShadowingDynamicImportArgsAndPostExportConst(t *testing.T) {
	src := []byte(`import { run as exec } from "./jobs";

const timeoutMs = 500;
const defaultRetries = 3;

export { timeoutMs };
export default defaultRetries;

export function invokeParam(exec: () => void) {
  return exec();
}

export function invokeLocal() {
  const exec = () => 1;
  return exec();
}

export function invokeImported() {
  return exec();
}

export async function loadDynamic() {
  const a = await import(chooseModule());
  const b = require(resolvePath());
  return [a, b];
}
`)
	syms, edges, err := ExtractWithEdges("typescript", "src/shadow.ts", src)
	if err != nil {
		t.Fatalf("ExtractWithEdges: %v", err)
	}
	byName := make(map[string]Symbol, len(syms))
	for _, s := range syms {
		byName[s.Name] = s
	}
	if c, ok := byName["timeoutMs"]; !ok || c.Kind != "const" || !c.IsExported {
		t.Fatalf("expected post-exported const timeoutMs indexed with IsExported=true, got %+v", c)
	}
	if c, ok := byName["defaultRetries"]; !ok || c.Kind != "const" || !c.IsExported {
		t.Fatalf("expected default-exported const defaultRetries indexed with IsExported=true, got %+v", c)
	}

	hasCall := func(caller, callee, qual string) bool {
		for _, e := range edges {
			if e.Kind == "calls" && e.CallerQualifiedName == caller && e.CalleeName == callee && (qual == "" || e.CalleeQualifiedName == qual) {
				return true
			}
		}
		return false
	}
	if hasCall("invokeParam", "run", "") {
		t.Fatalf("parameter exec must shadow imported alias run; edges=%+v", edges)
	}
	if !hasCall("invokeParam", "exec", "exec") {
		t.Fatalf("expected invokeParam -> exec; edges=%+v", edges)
	}
	if hasCall("invokeLocal", "run", "") {
		t.Fatalf("local const exec must shadow imported alias run; edges=%+v", edges)
	}
	if !hasCall("invokeImported", "run", "src/jobs.run") {
		t.Fatalf("expected unshadowed invokeImported -> src/jobs.run; edges=%+v", edges)
	}
	if !hasCall("loadDynamic", "chooseModule", "chooseModule") {
		t.Fatalf("expected import(chooseModule()) to preserve chooseModule call; edges=%+v", edges)
	}
	if !hasCall("loadDynamic", "resolvePath", "resolvePath") {
		t.Fatalf("expected require(resolvePath()) to preserve resolvePath call; edges=%+v", edges)
	}
}
