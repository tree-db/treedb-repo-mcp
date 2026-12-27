package symbols

import "testing"

func TestExtractWithEdges_PolyglotWave4B(t *testing.T) {
	cases := []struct {
		lang       string
		path       string
		src        string
		wantSym    string
		wantKind   string
		wantCaller string
		wantCallee string
	}{
		{
			lang: "csharp",
			path: "Services/AuthService.cs",
			src: `using System;
namespace App.Services {
    public class AuthService {
        public void Login() {
            Validate();
        }
        private void Validate() {}
    }
}
`,
			wantSym:    "Login",
			wantKind:   "method",
			wantCaller: "App.Services.AuthService.Login",
			wantCallee: "Validate",
		},
		{
			lang: "kotlin",
			path: "src/AuthService.kt",
			src: `import com.acme.Tokens
class AuthService {
    fun login() {
        validate()
    }
    private fun validate() {}
}
`,
			wantSym:    "login",
			wantKind:   "method",
			wantCaller: "AuthService.login",
			wantCallee: "validate",
		},
		{
			lang: "swift",
			path: "Sources/AuthService.swift",
			src: `import Foundation
class AuthService {
    func login() {
        validate()
    }
    private func validate() {}
}
`,
			wantSym:    "login",
			wantKind:   "method",
			wantCaller: "AuthService.login",
			wantCallee: "validate",
		},
		{
			lang: "ruby",
			path: "lib/auth_service.rb",
			src: `require_relative "tokens"
module Auth
  class Service
    def login
      validate()
    end
    def validate
    end
  end
end
`,
			wantSym:    "login",
			wantKind:   "method",
			wantCaller: "Auth::Service::login",
			wantCallee: "validate",
		},
		{
			lang: "php",
			path: "src/AuthService.php",
			src: `<?php
namespace App\Auth;
use App\Tokens;
class AuthService {
    public function login() {
        validate();
    }
}
`,
			wantSym:    "login",
			wantKind:   "method",
			wantCaller: `App\Auth\AuthService\login`,
			wantCallee: "validate",
		},
		{
			lang: "scala",
			path: "src/AuthService.scala",
			src: `import scala.util.Try
class AuthService {
  def login(): Unit = {
    validate()
  }
  def validate(): Unit = {}
}
`,
			wantSym:    "login",
			wantKind:   "method",
			wantCaller: "AuthService.login",
			wantCallee: "validate",
		},
	}

	for _, tc := range cases {
		t.Run(tc.lang, func(t *testing.T) {
			syms, edges, err := ExtractWithEdges(tc.lang, tc.path, []byte(tc.src))
			if err != nil {
				t.Fatalf("ExtractWithEdges(%s): %v", tc.lang, err)
			}
			foundSym := false
			for _, s := range syms {
				if s.Name == tc.wantSym && s.Kind == tc.wantKind {
					foundSym = true
					break
				}
			}
			if !foundSym {
				t.Fatalf("%s: missing symbol %s (%s); got syms=%+v", tc.lang, tc.wantSym, tc.wantKind, syms)
			}
			foundEdge := false
			for _, e := range edges {
				if e.Kind == "calls" && e.CalleeName == tc.wantCallee && e.CallerQualifiedName == tc.wantCaller {
					foundEdge = true
					break
				}
			}
			if !foundEdge {
				t.Fatalf("%s: missing call edge %s -> %s; got edges=%+v", tc.lang, tc.wantCaller, tc.wantCallee, edges)
			}
			if got := SymbolsVersionForLang(tc.lang, tc.path); got != polyglotSymbolsVersion {
				t.Fatalf("%s: SymbolsVersionForLang = %q, want %q", tc.lang, got, polyglotSymbolsVersion)
			}
		})
	}
}

func TestExtractWithEdges_PolyglotWave4B_EdgeCases(t *testing.T) {
	t.Run("csharp_file_scoped_namespace", func(t *testing.T) {
		src := `using System; // core
namespace App.Services;
public class AuthService {
    public void Login() { Validate(); }
    private void Validate() {}
}
`
		syms, edges, err := ExtractWithEdges("csharp", "AuthService.cs", []byte(src))
		if err != nil {
			t.Fatal(err)
		}
		var sawLogin, sawPrivateExported bool
		for _, s := range syms {
			if s.QualifiedName == "App.Services.AuthService.Login" && s.IsExported {
				sawLogin = true
			}
			if s.Name == "Validate" && s.IsExported {
				sawPrivateExported = true
			}
		}
		if !sawLogin || sawPrivateExported {
			t.Fatalf("unexpected syms: %+v", syms)
		}
		var sawImp bool
		for _, e := range edges {
			if e.Kind == "imports" && e.CalleeQualifiedName == "System" {
				sawImp = true
			}
		}
		if !sawImp {
			t.Fatalf("missing System import (comment strip?): %+v", edges)
		}
	})

	t.Run("kotlin_companion_object_and_expr_body", func(t *testing.T) {
		src := `class AuthService {
    fun login() { validate() }
    private fun validate() {}
    companion object {
        fun make() = AuthService()
    }
}
`
		syms, edges, err := ExtractWithEdges("kotlin", "AuthService.kt", []byte(src))
		if err != nil {
			t.Fatal(err)
		}
		var sawMake, sawValidatePrivate bool
		for _, s := range syms {
			if s.QualifiedName == "AuthService.make" && s.IsDef {
				sawMake = true
			}
			if s.Name == "validate" && !s.IsExported {
				sawValidatePrivate = true
			}
		}
		if !sawMake || !sawValidatePrivate {
			t.Fatalf("unexpected kotlin syms: %+v", syms)
		}
		var sawCall bool
		for _, e := range edges {
			if e.Kind == "calls" && e.CallerQualifiedName == "AuthService.make" && e.CalleeName == "AuthService" {
				sawCall = true
			}
		}
		if !sawCall {
			t.Fatalf("missing kotlin companion call edge: %+v", edges)
		}
	})

	t.Run("scala_object_and_new_expr", func(t *testing.T) {
		src := `class AuthService {
  def login(): Unit = {}
}
object AuthService {
  def apply(): AuthService = new AuthService()
}
`
		_, edges, err := ExtractWithEdges("scala", "AuthService.scala", []byte(src))
		if err != nil {
			t.Fatal(err)
		}
		var sawNew bool
		for _, e := range edges {
			if e.Kind == "calls" && e.CallerQualifiedName == "AuthService.apply" && e.CalleeName == "AuthService" {
				sawNew = true
			}
		}
		if !sawNew {
			t.Fatalf("missing scala instance_expression call edge: %+v", edges)
		}
	})

	t.Run("ruby_receiver_require_and_singleton_class", func(t *testing.T) {
		src := `require_relative "tokens"
module Auth
  class Service
    class << self
      def build
        params.require(key_name())
        config.require("auth")
      end
    end
  end
end
`
		syms, edges, err := ExtractWithEdges("ruby", "lib/service.rb", []byte(src))
		if err != nil {
			t.Fatal(err)
		}
		sawBuild := false
		for _, s := range syms {
			if s.QualifiedName == "Auth::Service::build" && s.Kind == "method" {
				sawBuild = true
			}
		}
		if !sawBuild {
			t.Fatalf("missing ruby singleton_class method build: %+v", syms)
		}
		var sawTokensImp, sawAuthImp, sawKeyNameCall, sawParamsRequire bool
		for _, e := range edges {
			if e.Kind == "imports" && e.CalleeQualifiedName == "tokens" {
				sawTokensImp = true
			}
			if e.Kind == "imports" && e.CalleeQualifiedName == "auth" {
				sawAuthImp = true
			}
			if e.Kind == "calls" && e.CalleeName == "key_name" {
				sawKeyNameCall = true
			}
			if e.Kind == "calls" && e.CalleeQualifiedName == "params.require" {
				sawParamsRequire = true
			}
		}
		if !sawTokensImp || sawAuthImp || !sawKeyNameCall || !sawParamsRequire {
			t.Fatalf("ruby require bug: tokens=%v auth=%v key_name=%v params.require=%v edges=%+v",
				sawTokensImp, sawAuthImp, sawKeyNameCall, sawParamsRequire, edges)
		}
	})

	t.Run("php_public_default_imports_new_and_nullsafe", func(t *testing.T) {
		src := `<?php
namespace App\Auth;
use App\Tokens; # auth tokens
use App\Services\{AuthService, UserService as US};
class Handler {
    function handle($user, $method) {
        $svc = new \App\Core\Engine();
        $user?->validate();
        $this->check();
        $user->$method();
    }
    private function check() {}
}
`
		syms, edges, err := ExtractWithEdges("php", "src/Handler.php", []byte(src))
		if err != nil {
			t.Fatal(err)
		}
		var handleExported, checkPrivate bool
		for _, s := range syms {
			if s.Name == "handle" && s.IsExported {
				handleExported = true
			}
			if s.Name == "check" && !s.IsExported {
				checkPrivate = true
			}
		}
		if !handleExported || !checkPrivate {
			t.Fatalf("php visibility bug: handleExported=%v checkPrivate=%v syms=%+v", handleExported, checkPrivate, syms)
		}
		var sawTokens, sawAuthSvc, sawUserSvc, sawEngineNew, sawValidate, sawThisCheck, sawDynMethod bool
		for _, e := range edges {
			if e.Kind == "imports" && e.CalleeQualifiedName == `App\Tokens` {
				sawTokens = true
			}
			if e.Kind == "imports" && e.CalleeQualifiedName == `App\Services\AuthService` {
				sawAuthSvc = true
			}
			if e.Kind == "imports" && e.CalleeQualifiedName == `App\Services\UserService` {
				sawUserSvc = true
			}
			if e.Kind == "calls" && e.CalleeName == "Engine" {
				sawEngineNew = true
			}
			if e.Kind == "calls" && e.CalleeName == "validate" {
				sawValidate = true
			}
			if e.Kind == "calls" && e.CalleeQualifiedName == `App\Auth\Handler\check` {
				sawThisCheck = true
			}
			if e.Kind == "calls" && e.CalleeName == "$method" {
				sawDynMethod = true
			}
		}
		if !sawTokens || !sawAuthSvc || !sawUserSvc || !sawEngineNew || !sawValidate || !sawThisCheck || sawDynMethod {
			t.Fatalf("php edge bug: tokens=%v authSvc=%v userSvc=%v engine=%v validate=%v thisCheck=%v dyn=%v edges=%+v",
				sawTokens, sawAuthSvc, sawUserSvc, sawEngineNew, sawValidate, sawThisCheck, sawDynMethod, edges)
		}
	})

	t.Run("scala_private_grouped_import_and_package", func(t *testing.T) {
		src := `package com.acme
import scala.util.{Try, Success as Ok}
class Runner {
  def run(): Unit = {
    val buf = new ListBuffer[String]()
    parse[Config](buf)
  }
  private def secret(): Unit = {}
}
`
		syms, edges, err := ExtractWithEdges("scala", "Runner.scala", []byte(src))
		if err != nil {
			t.Fatal(err)
		}
		var sawRun, secretPrivate bool
		for _, s := range syms {
			if s.QualifiedName == "com.acme.Runner.run" && s.IsExported {
				sawRun = true
			}
			if s.Name == "secret" && !s.IsExported {
				secretPrivate = true
			}
		}
		if !sawRun || !secretPrivate {
			t.Fatalf("scala sym/visibility bug: sawRun=%v secretPrivate=%v syms=%+v", sawRun, secretPrivate, syms)
		}
		var sawTry, sawSuccess, sawLB, sawParse bool
		for _, e := range edges {
			if e.Kind == "imports" && e.CalleeQualifiedName == "scala.util.Try" {
				sawTry = true
			}
			if e.Kind == "imports" && e.CalleeQualifiedName == "scala.util.Success" {
				sawSuccess = true
			}
			if e.Kind == "calls" && e.CalleeName == "ListBuffer" {
				sawLB = true
			}
			if e.Kind == "calls" && e.CalleeName == "parse" {
				sawParse = true
			}
		}
		if !sawTry || !sawSuccess || !sawLB || !sawParse {
			t.Fatalf("scala edge bug: try=%v success=%v lb=%v parse=%v edges=%+v",
				sawTry, sawSuccess, sawLB, sawParse, edges)
		}
	})

	t.Run("kotlin_annotation_and_csharp_interface_and_generics", func(t *testing.T) {
		ktSrc := `package com.acme
import com.acme.Foo as Bar
class Svc {
    @Deprecated("use privateApi")
    public fun login() {}
}
`
		ktSyms, ktEdges, err := ExtractWithEdges("kotlin", "Svc.kt", []byte(ktSrc))
		if err != nil {
			t.Fatal(err)
		}
		var sawLoginPublic, sawFooImport bool
		for _, s := range ktSyms {
			if s.QualifiedName == "com.acme.Svc.login" && s.IsExported {
				sawLoginPublic = true
			}
		}
		for _, e := range ktEdges {
			if e.Kind == "imports" && e.CalleeQualifiedName == "com.acme.Foo" {
				sawFooImport = true
			}
		}
		if !sawLoginPublic || !sawFooImport {
			t.Fatalf("kotlin bug: loginPublic=%v fooImport=%v syms=%+v edges=%+v", sawLoginPublic, sawFooImport, ktSyms, ktEdges)
		}

		csSrc := `global using System.Linq;
using Json = System.Text.Json;
public interface IAuth {
    void Verify();
}
public class Auth {
    public void Run() {
        JsonSerializer.Deserialize<User>(s);
        getService().Login();
    }
}
`
		csSyms, csEdges, err := ExtractWithEdges("csharp", "Auth.cs", []byte(csSrc))
		if err != nil {
			t.Fatal(err)
		}
		var verifyExported, sawLinq, sawJson, sawDeser, sawChained bool
		for _, s := range csSyms {
			if s.Name == "Verify" && s.IsExported {
				verifyExported = true
			}
		}
		for _, e := range csEdges {
			if e.Kind == "imports" && e.CalleeQualifiedName == "System.Linq" {
				sawLinq = true
			}
			if e.Kind == "imports" && e.CalleeQualifiedName == "System.Text.Json" {
				sawJson = true
			}
			if e.Kind == "calls" && e.CalleeName == "Deserialize" {
				sawDeser = true
			}
			if e.Kind == "calls" && e.CalleeQualifiedName == "getService().Login" {
				sawChained = true
			}
		}
		if !verifyExported || !sawLinq || !sawJson || !sawDeser || sawChained {
			t.Fatalf("csharp bug: verify=%v linq=%v json=%v deser=%v chained=%v syms=%+v edges=%+v",
				verifyExported, sawLinq, sawJson, sawDeser, sawChained, csSyms, csEdges)
		}
	})

	t.Run("same_line_byte_range_caller_attribution", func(t *testing.T) {
		src := `class C { public void A() { X(); } public void B() { Y(); } }`
		_, edges, err := ExtractWithEdges("csharp", "C.cs", []byte(src))
		if err != nil {
			t.Fatal(err)
		}
		var sawAX, sawBY bool
		for _, e := range edges {
			if e.Kind == "calls" && e.CalleeName == "X" && e.CallerQualifiedName == "C.A" {
				sawAX = true
			}
			if e.Kind == "calls" && e.CalleeName == "Y" && e.CallerQualifiedName == "C.B" {
				sawBY = true
			}
		}
		if !sawAX || !sawBY {
			t.Fatalf("same-line attribution bug: ax=%v by=%v edges=%+v", sawAX, sawBY, edges)
		}
	})

	t.Run("scala_braced_and_chained_packages_and_multi_imports", func(t *testing.T) {
		src := `import foo.A, bar.{B, C as C1}
package foo {
  class Inside {}
}
class Outside {}
`
		syms, edges, err := ExtractWithEdges("scala", "Pkg.scala", []byte(src))
		if err != nil {
			t.Fatal(err)
		}
		var sawInside, sawOutside, sawLeak bool
		for _, s := range syms {
			if s.QualifiedName == "foo.Inside" {
				sawInside = true
			}
			if s.QualifiedName == "Outside" {
				sawOutside = true
			}
			if s.QualifiedName == "foo.Outside" {
				sawLeak = true
			}
		}
		if !sawInside || !sawOutside || sawLeak {
			t.Fatalf("scala package block bug: inside=%v outside=%v leak=%v syms=%+v", sawInside, sawOutside, sawLeak, syms)
		}
		var sawA, sawB, sawC bool
		for _, e := range edges {
			if e.Kind == "imports" && e.CalleeQualifiedName == "foo.A" {
				sawA = true
			}
			if e.Kind == "imports" && e.CalleeQualifiedName == "bar.B" {
				sawB = true
			}
			if e.Kind == "imports" && e.CalleeQualifiedName == "bar.C" {
				sawC = true
			}
		}
		if !sawA || !sawB || !sawC {
			t.Fatalf("scala multi-import bug: a=%v b=%v c=%v edges=%+v", sawA, sawB, sawC, edges)
		}

		chainSrc := "package foo\npackage bar\nclass Nested {}\n"
		chainSyms, _, err := ExtractWithEdges("scala", "Chain.scala", []byte(chainSrc))
		if err != nil {
			t.Fatal(err)
		}
		sawNested := false
		for _, s := range chainSyms {
			if s.QualifiedName == "foo.bar.Nested" {
				sawNested = true
			}
		}
		if !sawNested {
			t.Fatalf("scala consecutive package prefix bug: syms=%+v", chainSyms)
		}
	})

	t.Run("php_multi_clause_use", func(t *testing.T) {
		src := `<?php
use App\A as A1, App\B;
`
		_, edges, err := ExtractWithEdges("php", "uses.php", []byte(src))
		if err != nil {
			t.Fatal(err)
		}
		var sawA, sawB bool
		for _, e := range edges {
			if e.Kind == "imports" && e.CalleeQualifiedName == `App\A` {
				sawA = true
			}
			if e.Kind == "imports" && e.CalleeQualifiedName == `App\B` {
				sawB = true
			}
		}
		if !sawA || !sawB {
			t.Fatalf("php multi-clause use bug: a=%v b=%v edges=%+v", sawA, sawB, edges)
		}
	})

	t.Run("round2_chained_bare_php_abs_static_and_internal_visibility", func(t *testing.T) {
		csSrc := `class C { void RunAll() { Make().Run(); } }`
		_, csEdges, err := ExtractWithEdges("csharp", "C.cs", []byte(csSrc))
		if err != nil {
			t.Fatal(err)
		}
		var sawBareRun, sawChainedRun bool
		for _, e := range csEdges {
			if e.Kind == "calls" && e.CalleeName == "Run" && e.CalleeQualifiedName == "Run" {
				sawBareRun = true
			}
			if e.Kind == "calls" && e.CalleeQualifiedName == "Make().Run" {
				sawChainedRun = true
			}
		}
		if !sawBareRun || sawChainedRun {
			t.Fatalf("csharp chained bare call bug: bare=%v chained=%v edges=%+v", sawBareRun, sawChainedRun, csEdges)
		}

		phpSrc := `<?php
namespace App\Caller;
class Entry {
    public function go() {
        \App\Tools\Worker::run();
    }
}
`
		_, phpEdges, err := ExtractWithEdges("php", "Entry.php", []byte(phpSrc))
		if err != nil {
			t.Fatal(err)
		}
		sawWorkerRun := false
		for _, e := range phpEdges {
			if e.Kind == "calls" && e.CalleeName == "run" && e.CalleeQualifiedName == `App\Tools\Worker\run` {
				sawWorkerRun = true
			}
		}
		if !sawWorkerRun {
			t.Fatalf("php abs static call normalization bug: edges=%+v", phpEdges)
		}

		ktSrc := `class Svc { internal fun helper() {} public fun api() {} }`
		ktSyms, _, err := ExtractWithEdges("kotlin", "Svc.kt", []byte(ktSrc))
		if err != nil {
			t.Fatal(err)
		}
		var ktHelperPriv, ktAPIPub bool
		for _, s := range ktSyms {
			if s.Name == "helper" && !s.IsExported {
				ktHelperPriv = true
			}
			if s.Name == "api" && s.IsExported {
				ktAPIPub = true
			}
		}
		if !ktHelperPriv || !ktAPIPub {
			t.Fatalf("kotlin internal visibility bug: helperPriv=%v apiPub=%v syms=%+v", ktHelperPriv, ktAPIPub, ktSyms)
		}

		swSrc := "class Svc {\n    func internalHelper() {}\n    public func api() {}\n}\n"
		swSyms, _, err := ExtractWithEdges("swift", "Svc.swift", []byte(swSrc))
		if err != nil {
			t.Fatal(err)
		}
		var swHelperPriv, swAPIPub bool
		for _, s := range swSyms {
			if s.Name == "internalHelper" && !s.IsExported {
				swHelperPriv = true
			}
			if s.Name == "api" && s.IsExported {
				swAPIPub = true
			}
		}
		if !swHelperPriv || !swAPIPub {
			t.Fatalf("swift default internal visibility bug: helperPriv=%v apiPub=%v syms=%+v", swHelperPriv, swAPIPub, swSyms)
		}
	})
}
