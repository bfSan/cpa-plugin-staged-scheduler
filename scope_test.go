package main

import (
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// Scope isolation adds a second rule table keyed by caller scope. The tests
// below pin the four properties that decide whether the feature is safe:
//
//   - switched off, it changes nothing (a staged configuration must not alter
//     live routing);
//   - switched on, a scoped rule wins over the global rule of the same name;
//   - a model the scope does not mention falls back to the global rule, so
//     partial isolation does not require restating every ladder;
//   - isolation cannot be bypassed by an unidentified caller or by a scope that
//     has no table of its own.

const (
	scopeAlpha = "d66e70bffd410d852091e8987d47db72dadb15bd5ff3adf79be21afcd18228b2"
	scopeBeta  = "3178c207645132badb56e19dda732b05a1a6358421ffddc24725f54034f4a51b"
)

func candidate(id, provider string) pluginapi.SchedulerAuthCandidate {
	return pluginapi.SchedulerAuthCandidate{ID: id, Provider: provider, Status: "active"}
}

func pickWithScope(p *schedulerPlugin, model, scope string, candidates ...pluginapi.SchedulerAuthCandidate) pluginapi.SchedulerPickResponse {
	metadata := map[string]any{}
	if scope != "" {
		metadata[callerScopeMetadataKey] = scope
	}
	return p.Pick(pluginapi.SchedulerPickRequest{
		Model:      model,
		Options:    pluginapi.SchedulerOptions{Metadata: metadata},
		Candidates: candidates,
	})
}

// configure builds a plugin from a YAML document the way the host does.
func configure(t *testing.T, yaml string) *schedulerPlugin {
	t.Helper()
	p := newSchedulerPlugin()
	if err := p.Reconfigure([]byte(yaml)); err != nil {
		t.Fatalf("Reconfigure: %v", err)
	}
	return p
}

// TestScopeIsolationOffIgnoresScopes is the compatibility guarantee: with the
// switch off, a scoped rule must never be consulted, whatever the scopes section
// says. An operator staging a configuration has to be able to verify that
// flipping the switch is what changes behaviour.
func TestScopeIsolationOffIgnoresScopes(t *testing.T) {
	p := configure(t, `
scope_isolation: false
rules:
  glm-5.3:
    strategy: staged
    stages:
      - name: mixed
        mode: first
        accounts: [workbuddy-a.json, qoder-cn.json]
scopes:
  `+scopeAlpha+`:
    label: workbuddy only
    rules:
      glm-5.3:
        strategy: staged
        stages:
          - name: wb
            mode: first
            accounts: [workbuddy-a.json]
`)

	// The scoped caller is offered both accounts; the global ladder must win.
	got := pickWithScope(p, "glm-5.3", scopeAlpha,
		candidate("workbuddy-a.json", "workbuddy"),
		candidate("qoder-cn.json", "qoder"))
	if !got.Handled || got.AuthID != "workbuddy-a.json" {
		t.Fatalf("pick = %+v, want global ladder head workbuddy-a.json", got)
	}

	// With the global head withdrawn, the global ladder falls through to qoder.
	// A scoped rule would have refused, so this proves scopes were not consulted.
	got = pickWithScope(p, "glm-5.3", scopeAlpha, candidate("qoder-cn.json", "qoder"))
	if !got.Handled || got.AuthID != "qoder-cn.json" {
		t.Fatalf("pick = %+v, want global fallthrough qoder-cn.json", got)
	}
}

// TestScopeRuleOverridesGlobal is the isolation guarantee: once switched on, a
// scoped rule replaces the global rule of the same name for that caller only.
func TestScopeRuleOverridesGlobal(t *testing.T) {
	p := configure(t, `
scope_isolation: true
rules:
  glm-5.3:
    strategy: staged
    stages:
      - name: mixed
        mode: first
        accounts: [workbuddy-a.json, qoder-cn.json]
scopes:
  `+scopeAlpha+`:
    rules:
      glm-5.3:
        strategy: staged
        stages:
          - name: wb-only
            mode: first
            accounts: [workbuddy-b.json]
`)

	got := pickWithScope(p, "glm-5.3", scopeAlpha,
		candidate("workbuddy-a.json", "workbuddy"),
		candidate("workbuddy-b.json", "workbuddy"),
		candidate("qoder-cn.json", "qoder"))
	if !got.Handled || got.AuthID != "workbuddy-b.json" {
		t.Fatalf("scoped pick = %+v, want workbuddy-b.json", got)
	}

	// A different caller, and an unidentified one, keep the global ladder.
	for _, scope := range []string{scopeBeta, ""} {
		got = pickWithScope(p, "glm-5.3", scope,
			candidate("workbuddy-a.json", "workbuddy"),
			candidate("qoder-cn.json", "qoder"))
		if !got.Handled || got.AuthID != "workbuddy-a.json" {
			t.Fatalf("scope %q pick = %+v, want global head workbuddy-a.json", scope, got)
		}
	}
}

// TestScopeFallsBackToGlobalForUnlistedModels is what makes partial isolation
// usable: a scope may take over the models it cares about and inherit the rest.
func TestScopeFallsBackToGlobalForUnlistedModels(t *testing.T) {
	p := configure(t, `
scope_isolation: true
rules:
  glm-5.3:
    strategy: staged
    stages:
      - name: mixed
        mode: first
        accounts: [workbuddy-a.json, qoder-cn.json]
  deepseek-v4.1-flash:
    strategy: staged
    stages:
      - name: mixed
        mode: first
        accounts: [trae.json, workbuddy-a.json]
scopes:
  `+scopeAlpha+`:
    rules:
      glm-5.3:
        strategy: staged
        stages:
          - name: wb-only
            mode: first
            accounts: [workbuddy-b.json]
`)

	// The scoped model uses the scope rule.
	got := pickWithScope(p, "glm-5.3", scopeAlpha,
		candidate("workbuddy-b.json", "workbuddy"),
		candidate("qoder-cn.json", "qoder"))
	if !got.Handled || got.AuthID != "workbuddy-b.json" {
		t.Fatalf("scoped model pick = %+v, want workbuddy-b.json", got)
	}

	// The model the scope does not mention falls back to the global ladder.
	got = pickWithScope(p, "deepseek-v4.1-flash", scopeAlpha,
		candidate("trae.json", "trae"),
		candidate("workbuddy-a.json", "workbuddy"))
	if !got.Handled || got.AuthID != "trae.json" {
		t.Fatalf("unscoped model pick = %+v, want global head trae.json", got)
	}
}

// TestScopedStrictLadderCannotBeBypassed is the security property. A scoped
// strict ladder names the accounts that caller may use; when none of them is
// offered, the pick must be refused rather than handed back to the host's
// selector, which would choose from the same pool and leak the caller onto an
// account its scope never named.
func TestScopedStrictLadderCannotBeBypassed(t *testing.T) {
	p := configure(t, `
scope_isolation: true
rules:
  glm-5.3:
    strategy: staged
    stages:
      - name: mixed
        mode: first
        accounts: [qoder-cn.json]
scopes:
  `+scopeAlpha+`:
    rules:
      glm-5.3:
        strategy: staged
        stages:
          - name: wb-only
            mode: first
            accounts: [workbuddy-b.json]
`)

	got := pickWithScope(p, "glm-5.3", scopeAlpha, candidate("qoder-cn.json", "qoder"))
	if !got.Handled || !got.Reject {
		t.Fatalf("pick = %+v, want a terminal rejection", got)
	}
	if got.AuthID != "" {
		t.Fatalf("rejected pick returned AuthID %q, want none", got.AuthID)
	}
	if !strings.Contains(got.RejectReason, "glm-5.3") {
		t.Errorf("RejectReason = %q, want it to name the model rather than a scope digest", got.RejectReason)
	}
}

// TestScopedExcludeHandsBack keeps the other half of the unlisted contract
// available inside a scope: an operator who wants a fallback can still ask for
// one explicitly.
func TestScopedExcludeHandsBack(t *testing.T) {
	p := configure(t, `
scope_isolation: true
scopes:
  `+scopeAlpha+`:
    rules:
      glm-5.3:
        strategy: staged
        unlisted: exclude
        stages:
          - name: wb-only
            mode: first
            accounts: [workbuddy-b.json]
`)

	got := pickWithScope(p, "glm-5.3", scopeAlpha, candidate("qoder-cn.json", "qoder"))
	if got.Handled {
		t.Fatalf("pick = %+v, want a hand-back (Handled false)", got)
	}
}

// TestScopeCursorsAreIndependent pins the rotation state. Two callers running
// different ladders over one model name must not share a cursor, or one caller's
// rotation position would be advanced by the other's traffic.
func TestScopeCursorsAreIndependent(t *testing.T) {
	p := configure(t, `
scope_isolation: true
rules:
  glm-5.3:
    strategy: staged
    stages:
      - name: global
        mode: weighted-round-robin
        accounts: [g1.json, g2.json]
scopes:
  `+scopeAlpha+`:
    rules:
      glm-5.3:
        strategy: staged
        stages:
          - name: alpha
            mode: weighted-round-robin
            accounts: [a1.json, a2.json]
`)

	alpha := []pluginapi.SchedulerAuthCandidate{
		candidate("a1.json", "workbuddy"),
		candidate("a2.json", "workbuddy"),
	}
	global := []pluginapi.SchedulerAuthCandidate{
		candidate("g1.json", "qoder"),
		candidate("g2.json", "qoder"),
	}

	// Advance the scoped caller's cursor twice.
	first := pickWithScope(p, "glm-5.3", scopeAlpha, alpha...)
	second := pickWithScope(p, "glm-5.3", scopeAlpha, alpha...)
	if first.AuthID == second.AuthID {
		t.Fatalf("scoped rotation did not advance: %q then %q", first.AuthID, second.AuthID)
	}

	// The global caller must still start at its own head, unaffected.
	got := pickWithScope(p, "glm-5.3", scopeBeta, global...)
	if got.AuthID != "g1.json" {
		t.Fatalf("global pick = %q, want g1.json (cursor must not be shared)", got.AuthID)
	}
}

// TestScopeSessionBindingsAreIsolated pins the same property for stickiness: a
// binding made under one scope must not be honoured under another, even when the
// session identity and model name are identical.
func TestScopeSessionBindingsAreIsolated(t *testing.T) {
	p := configure(t, `
scope_isolation: true
session_affinity: true
session_affinity_ttl: 1h
rules:
  glm-5.3:
    strategy: staged
    stages:
      - name: global
        mode: weighted-round-robin
        accounts: [g1.json, g2.json]
scopes:
  `+scopeAlpha+`:
    rules:
      glm-5.3:
        strategy: staged
        stages:
          - name: alpha
            mode: weighted-round-robin
            accounts: [a1.json, a2.json]
`)

	headers := map[string][]string{"X-Session-Id": {"shared-session"}}
	pick := func(scope string, candidates ...pluginapi.SchedulerAuthCandidate) pluginapi.SchedulerPickResponse {
		metadata := map[string]any{}
		if scope != "" {
			metadata[callerScopeMetadataKey] = scope
		}
		return p.Pick(pluginapi.SchedulerPickRequest{
			Model:      "glm-5.3",
			Options:    pluginapi.SchedulerOptions{Headers: headers, Metadata: metadata},
			Candidates: candidates,
		})
	}

	alpha := []pluginapi.SchedulerAuthCandidate{candidate("a1.json", "workbuddy"), candidate("a2.json", "workbuddy")}
	global := []pluginapi.SchedulerAuthCandidate{candidate("g1.json", "qoder"), candidate("g2.json", "qoder")}

	bound := pick(scopeAlpha, alpha...)
	if bound.AuthID == "" {
		t.Fatal("scoped pick returned no account")
	}

	// Same session id and model, different scope: the global ladder must run on
	// its own and never return the scoped caller's account.
	for i := 0; i < 4; i++ {
		got := pick(scopeBeta, global...)
		if got.AuthID == "a1.json" || got.AuthID == "a2.json" {
			t.Fatalf("global caller inherited scoped binding %q", got.AuthID)
		}
	}

	// And the scoped caller keeps its own stickiness, even though the global
	// caller has been using the same session id in between: a binding is scoped,
	// so the other caller neither reads nor overwrites it.
	again := pick(scopeAlpha, alpha...)
	if again.AuthID != bound.AuthID {
		t.Fatalf("scoped session lost its binding: %q then %q", bound.AuthID, again.AuthID)
	}
}

// TestNormalizeCallerScopeRejectsNonDigests keeps a mistyped scope from silently
// disabling isolation. A key that can never match the host's digest would
// otherwise be accepted and quietly do nothing.
func TestNormalizeCallerScopeRejectsNonDigests(t *testing.T) {
	valid := map[string]string{
		scopeAlpha:                  scopeAlpha,
		strings.ToUpper(scopeAlpha): scopeAlpha,
		"  " + scopeAlpha + "  ":    scopeAlpha,
	}
	for input, want := range valid {
		if got := normalizeCallerScope(input); got != want {
			t.Errorf("normalizeCallerScope(%q) = %q, want %q", input, got, want)
		}
	}

	invalid := []string{
		"",
		"   ",
		"workbuddy",
		"sk-live-key",
		strings.Repeat("g", 64), // 64 chars, not hex
		scopeAlpha[:63],
		scopeAlpha + "0",
	}
	for _, input := range invalid {
		if got := normalizeCallerScope(input); got != "" {
			t.Errorf("normalizeCallerScope(%q) = %q, want rejection", input, got)
		}
	}
}

// TestReconfigureRejectsBadScopes checks that a broken scope table fails the
// whole reconfigure. The host accepts the PATCH and writes it first, so a
// validation error here is what stops a bad configuration from taking effect.
func TestReconfigureRejectsBadScopes(t *testing.T) {
	cases := map[string]string{
		"non-digest scope key": `
scope_isolation: true
scopes:
  workbuddy:
    rules: {}
`,
		"unsupported strategy in scope": `
scope_isolation: true
scopes:
  ` + scopeAlpha + `:
    rules:
      glm-5.3:
        strategy: nonsense
`,
		"staged scope rule without stages": `
scope_isolation: true
scopes:
  ` + scopeAlpha + `:
    rules:
      glm-5.3:
        strategy: staged
        stages: []
`,
		"negative weight in scope": `
scope_isolation: true
scopes:
  ` + scopeAlpha + `:
    rules:
      glm-5.3:
        strategy: provider-weighted-round-robin
        provider-weights:
          workbuddy: -1
`,
		"shared model listed twice in scope": `
scope_isolation: true
scopes:
  ` + scopeAlpha + `:
    rules:
      glm-5.3:
        strategy: round-robin
        models: [glm-5.3-flash, glm-5.3-flash]
`,
	}

	for name, yaml := range cases {
		t.Run(name, func(t *testing.T) {
			p := newSchedulerPlugin()
			if err := p.Reconfigure([]byte(yaml)); err == nil {
				t.Fatal("Reconfigure accepted an invalid scope table")
			}
		})
	}
}

// TestScopesValidatedWhileIsolationOff keeps a staged configuration honest: a
// typo in a scope table must surface at reconfigure time, not at the moment the
// switch is flipped in production.
func TestScopesValidatedWhileIsolationOff(t *testing.T) {
	p := newSchedulerPlugin()
	err := p.Reconfigure([]byte(`
scope_isolation: false
scopes:
  ` + scopeAlpha + `:
    rules:
      glm-5.3:
        strategy: nonsense
`))
	if err == nil {
		t.Fatal("Reconfigure accepted an invalid scope table while isolation was off")
	}
}

// TestScopeSharedModelsExpand checks that a scope rule's models: list resolves
// the same way a global one does, so an alias inside a scope is routable.
func TestScopeSharedModelsExpand(t *testing.T) {
	p := configure(t, `
scope_isolation: true
scopes:
  `+scopeAlpha+`:
    rules:
      glm-5.3:
        strategy: staged
        models: [gmodel]
        stages:
          - name: wb
            mode: first
            accounts: [workbuddy-b.json]
`)

	got := pickWithScope(p, "gmodel", scopeAlpha, candidate("workbuddy-b.json", "workbuddy"))
	if !got.Handled || got.AuthID != "workbuddy-b.json" {
		t.Fatalf("pick = %+v, want the shared scope ladder", got)
	}
}

// TestScopeWithoutRuleTableUsesGlobal covers a scope key that appears in the
// configuration but declares no rules of its own: such a caller is simply a
// caller using the global rules, which is how a key is added without having to
// write a rule for every model it may call.
func TestScopeWithoutRuleTableUsesGlobal(t *testing.T) {
	p := configure(t, `
scope_isolation: true
rules:
  glm-5.3:
    strategy: staged
    stages:
      - name: global
        mode: first
        accounts: [g1.json]
scopes:
  `+scopeAlpha+`:
    label: declared but empty
    rules: {}
`)

	got := pickWithScope(p, "glm-5.3", scopeAlpha, candidate("g1.json", "qoder"))
	if !got.Handled || got.AuthID != "g1.json" {
		t.Fatalf("pick = %+v, want the global ladder", got)
	}
}

// TestUnidentifiedCallerUsesGlobal covers a request with no caller scope at all
// (an unauthenticated or internal call). Inventing an identity would mean
// guessing, so such a request must use the global rules.
func TestUnidentifiedCallerUsesGlobal(t *testing.T) {
	p := configure(t, `
scope_isolation: true
rules:
  glm-5.3:
    strategy: staged
    stages:
      - name: global
        mode: first
        accounts: [g1.json]
scopes:
  `+scopeAlpha+`:
    rules:
      glm-5.3:
        strategy: staged
        stages:
          - name: alpha
            mode: first
            accounts: [a1.json]
`)

	for _, metadata := range []map[string]any{
		nil,
		{},
		{callerScopeMetadataKey: ""},
		{callerScopeMetadataKey: "not-a-digest"},
		{callerScopeMetadataKey: 42},
	} {
		got := p.Pick(pluginapi.SchedulerPickRequest{
			Model:      "glm-5.3",
			Options:    pluginapi.SchedulerOptions{Metadata: metadata},
			Candidates: []pluginapi.SchedulerAuthCandidate{candidate("g1.json", "qoder"), candidate("a1.json", "workbuddy")},
		})
		if !got.Handled || got.AuthID != "g1.json" {
			t.Fatalf("metadata %v pick = %+v, want the global ladder", metadata, got)
		}
	}
}
