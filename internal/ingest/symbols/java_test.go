package symbols

import (
	"strings"
	"testing"
)

func TestExtractWithEdges_JavaFirstClassFeatures(t *testing.T) {
	src := []byte(`package com.example.auth;

import com.example.core.BaseGuard;
import com.example.core.GuardPolicy;
import static com.example.util.Tokens.verifyToken;

@RestController
@Secured("ROLE_ADMIN")
public class AuthController extends BaseGuard implements GuardPolicy {
    @Override
    @Transactional
    public void handle(String token) {
        this.validate(token);
        super.checkQuota();
        verifyToken(token);
        Helper h = new Helper();
        runLater(this::validate);
        runLater(Helper::format);
    }

    private void validate(String token) {}

    void packageLocalHelper() {}

    public void shadowParam(String verifyToken) {
        verifyToken();
    }
}

interface Auditable {
    void audit();
    private void internalAudit() {}
}
`)

	syms, edges, err := ExtractWithEdges("java", "src/main/java/com/example/auth/AuthController.java", src)
	if err != nil {
		t.Fatalf("ExtractWithEdges(java): %v", err)
	}
	byQual := make(map[string]Symbol, len(syms))
	for _, s := range syms {
		byQual[s.QualifiedName] = s
	}

	ctrl, ok := byQual["AuthController"]
	if !ok {
		t.Fatalf("missing AuthController; syms=%+v", syms)
	}
	if !ctrl.IsExported || !strings.Contains(ctrl.Sig, "@RestController") || !strings.Contains(ctrl.Sig, "@Secured(\"ROLE_ADMIN\")") {
		t.Fatalf("expected exported AuthController with annotations in Sig, got %+v", ctrl)
	}
	handle, ok := byQual["AuthController.handle"]
	if !ok || !handle.IsExported || !strings.Contains(handle.Sig, "@Transactional") {
		t.Fatalf("expected exported handle with @Transactional, got %+v", handle)
	}
	if val, ok := byQual["AuthController.validate"]; !ok || val.IsExported {
		t.Fatalf("expected private validate IsExported=false, got %+v", val)
	}
	if pkgH, ok := byQual["AuthController.packageLocalHelper"]; !ok || pkgH.IsExported {
		t.Fatalf("expected package-private helper IsExported=false, got %+v", pkgH)
	}
	if aud, ok := byQual["Auditable.audit"]; !ok || !aud.IsExported {
		t.Fatalf("expected interface method Auditable.audit IsExported=true, got %+v", aud)
	}
	if iAud, ok := byQual["Auditable.internalAudit"]; !ok || iAud.IsExported {
		t.Fatalf("expected private interface method Auditable.internalAudit IsExported=false, got %+v", iAud)
	}

	hasEdge := func(kind, caller, callee, qual string) bool {
		for _, e := range edges {
			if e.Kind == kind && e.CallerQualifiedName == caller && e.CalleeName == callee &&
				(qual == "" || e.CalleeQualifiedName == qual) {
				return true
			}
		}
		return false
	}

	wantCalls := []struct {
		caller string
		name   string
		qual   string
	}{
		{"AuthController", "RestController", "RestController"},
		{"AuthController", "Secured", "Secured"},
		{"AuthController", "BaseGuard", "BaseGuard"},
		{"AuthController", "GuardPolicy", "GuardPolicy"},
		{"AuthController.handle", "Transactional", "Transactional"},
		{"AuthController.handle", "validate", "AuthController.validate"},
		{"AuthController.handle", "checkQuota", "BaseGuard.checkQuota"},
		{"AuthController.handle", "verifyToken", "Tokens.verifyToken"},
		{"AuthController.handle", "Helper", "Helper"},
		{"AuthController.handle", "format", "Helper.format"},
	}
	for _, w := range wantCalls {
		if !hasEdge("calls", w.caller, w.name, w.qual) {
			t.Errorf("missing Java call edge %s -> %s (%s); edges=%+v", w.caller, w.name, w.qual, edges)
		}
	}
	if hasEdge("calls", "AuthController.shadowParam", "verifyToken", "Tokens.verifyToken") {
		t.Fatalf("parameter verifyToken must shadow static import; edges=%+v", edges)
	}
	if got := SymbolsVersionForLang("java", "A.java"); got != javaSymbolsVersion {
		t.Fatalf("SymbolsVersionForLang(java) = %q, want %q", got, javaSymbolsVersion)
	}
	if got := EdgesVersionForLang("java", "A.java"); got != javaEdgesVersion {
		t.Fatalf("EdgesVersionForLang(java) = %q, want %q", got, javaEdgesVersion)
	}
}
