package main

import (
	"fmt"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

const (
	strategyFillFirst                  = "fill-first"
	strategyRoundRobin                 = "round-robin"
	strategyProviderWeightedRoundRobin = "provider-weighted-round-robin"
	strategyStaged                     = "staged"
	providerGroupByProvider            = "provider"
	providerGroupByBaseURL             = "base-url"
	maxProviderWeight                  = 1_000_000

	// stageModeFirst exhausts the stage's accounts in the order they are
	// listed: the first one present in the candidate set keeps receiving
	// traffic until the host stops offering it (cooldown, disable, quota
	// error). That is what "burn account A before touching B" means here.
	stageModeFirst = "first"
	// stageModeWeightedRoundRobin spreads picks across the stage's accounts,
	// either evenly or by weight.
	stageModeWeightedRoundRobin = "weighted-round-robin"
	// stageModeRoundRobin is accepted as a synonym for the weighted mode with
	// no weights, so an operator who writes the built-in strategy name is not
	// punished for it.
	stageModeRoundRobin = "round-robin"

	// defaultStageName labels a stage the operator left unnamed. Names are only
	// used for cursor keys and panel display, so an empty name must not fail a
	// configuration the operator otherwise got right.
	defaultStageName = "stage"

	// callerScopeMetadataKey is where the host publishes the irreversible
	// namespace of the downstream credential that made the request. The host
	// computes it once, after authentication, from the API key itself:
	//
	//	sha256("cli-proxy-api:caller-scope:v1\x00" + credential) -> hex
	//
	// It is deliberately the only identity this plugin reads. Parsing the
	// Authorization header here would mean re-implementing the host's own
	// derivation (including its query-parameter and malformed-header rules) and
	// drifting from it silently, so an absent or empty scope is treated as
	// "unidentified caller" rather than being recomputed.
	callerScopeMetadataKey = "caller_scope"

	// scopeKeySeparator joins a caller scope and a model into one cursor key.
	// A caller scope is lowercase hex and a model ID never contains this byte,
	// so the joined key cannot collide with a scope-less one.
	scopeKeySeparator = "\x00"
)

type stageConfig struct {
	// Name labels the stage. Optional; defaults to its position.
	Name string `yaml:"name"`
	// Mode is how accounts inside this stage are chosen.
	Mode string `yaml:"mode"`
	// Accounts lists credential IDs, matched against the candidate IDs the
	// host supplies (the auth file names, extension included).
	Accounts []string `yaml:"accounts"`
	// Weights optionally weights individual accounts inside this stage.
	Weights map[string]int64 `yaml:"weights"`
}

type ruleConfig struct {
	Strategy        string           `yaml:"strategy"`
	ProviderGroupBy string           `yaml:"provider-group-by"`
	ProviderWeights map[string]int64 `yaml:"provider-weights"`
	// Models lists the other model IDs that share this rule. The map key is
	// always the rule's canonical model, so a single ladder can serve an alias
	// and its upstream name without being written twice.
	Models []string `yaml:"models"`
	// Stages is the staged strategy's account ladder.
	Stages []stageConfig `yaml:"stages"`
	// Unlisted decides what a staged ladder does when it can produce no account at
	// all, because every account it names is unavailable:
	//
	//   strict  (default) refuse the pick, so nothing outside the ladder is ever
	//                     used and the ladder is a whitelist
	//   exclude           hand back to the host's built-in selector, which may
	//                     then pick a credential no stage named
	//
	// To spread load across every account after burning the first ones, name them
	// in the final stage; that fallback stays visible in the ladder and can carry
	// weights, which a mode that appended unlisted candidates could not.
	Unlisted string `yaml:"unlisted"`
	// sharedFrom records the rule this entry was expanded from, when this model
	// was listed under another rule's `models`. It is never configured and never
	// serialized; the panel uses it to show one row per ladder instead of one
	// row per alias.
	sharedFrom string `yaml:"-"`
}

// scopeConfig is one caller scope's private rule set.
//
// A scope is keyed by the host's caller_scope digest, never by the API key
// itself, so this file never holds a credential. Its rules have exactly the same
// shape as the global ones; the only difference is where they are looked up.
type scopeConfig struct {
	// Label is a free-form note for whoever edits the file. It never affects
	// matching, and a scope without one is perfectly valid.
	Label string `yaml:"label,omitempty"`
	// Rules are this scope's own rules. A model listed here overrides the global
	// rule of the same name for this caller only; a model absent here falls back
	// to the global rule, which is what makes "isolate only the models that need
	// it" expressible without copying every other ladder.
	Rules map[string]ruleConfig `yaml:"rules"`
}

// pluginConfig mirrors the shape CPA uses for its own routing switches: a plain
// bool to turn the feature on, a duration string for the binding lifetime, and a
// pointer bool for the sub-behaviour so "unset" stays distinguishable from an
// explicit false.
type pluginConfig struct {
	Rules map[string]ruleConfig `yaml:"rules"`

	// ScopeIsolation turns per-caller rule sets on. Off by default: with it off
	// the plugin behaves exactly as it did before scopes existed, whatever the
	// `scopes` section contains, so an operator can stage a configuration and
	// switch it on only once it has been reviewed.
	ScopeIsolation bool `yaml:"scope_isolation"`

	// Scopes holds per-caller rule sets, keyed by caller scope digest. It is
	// parsed and validated even when ScopeIsolation is off, so a typo in a
	// prepared configuration surfaces at reconfigure time rather than at the
	// moment the switch is flipped.
	Scopes map[string]scopeConfig `yaml:"scopes"`

	// SessionAffinity pins a session to one account across the whole ladder.
	// Off by default: the host's own session-affinity does not run once this
	// plugin answers, so before this existed a staged rule rotated every turn.
	// Turning it on restores stickiness for the models this plugin handles.
	SessionAffinity bool `yaml:"session_affinity"`

	// SessionAffinityTTL is how long a binding survives without being used.
	// Defaults to 1h, matching the host's own default. Accepts Go durations
	// such as "30m" or "2h30m".
	SessionAffinityTTL string `yaml:"session_affinity_ttl"`
}

// sessionPolicy is the normalized, validated form of the session switches. It is
// derived once per Reconfigure so the hot path does no parsing.
type sessionPolicy struct {
	enabled bool
	ttl     time.Duration
}

// defaultSessionTTL matches the host's own session-affinity default.
const defaultSessionTTL = time.Hour

// normalizeSessionPolicy validates the session switches. An unparsable or
// non-positive TTL is rejected rather than silently ignored: the operator asked
// for a lifetime and getting a different one without being told is worse than a
// startup error they can see.
func normalizeSessionPolicy(cfg pluginConfig) (sessionPolicy, error) {
	policy := sessionPolicy{enabled: cfg.SessionAffinity, ttl: defaultSessionTTL}

	if raw := strings.TrimSpace(cfg.SessionAffinityTTL); raw != "" {
		parsed, errParse := time.ParseDuration(raw)
		if errParse != nil {
			return sessionPolicy{}, fmt.Errorf("session_affinity_ttl %q is not a duration: %w", raw, errParse)
		}
		if parsed <= 0 {
			return sessionPolicy{}, fmt.Errorf("session_affinity_ttl %q must be positive", raw)
		}
		if parsed < time.Second {
			parsed = time.Second
		}
		policy.ttl = parsed
	}

	return policy, nil
}

type schedulerPlugin struct {
	mu                sync.Mutex
	config            pluginConfig
	groupCurrent      map[string]map[string]int64
	credentialCursors map[string]map[string]int
	// sessionBindings pins a session to an account within a weighted stage.
	// See session_affinity.go for why the plugin has to do this itself.
	sessionBindings map[string]sessionBinding
	// session is the validated session-affinity switches.
	session sessionPolicy
}

func newSchedulerPlugin() *schedulerPlugin {
	return &schedulerPlugin{
		groupCurrent:      make(map[string]map[string]int64),
		credentialCursors: make(map[string]map[string]int),
		sessionBindings:   make(map[string]sessionBinding),
	}
}

func (p *schedulerPlugin) Reconfigure(raw []byte) error {
	var decoded pluginConfig
	if err := yaml.Unmarshal(raw, &decoded); err != nil {
		return err
	}

	rules, err := normalizeRuleSet("model", decoded.Rules)
	if err != nil {
		return err
	}
	config := pluginConfig{Rules: rules, ScopeIsolation: decoded.ScopeIsolation}

	// Scopes are validated even while isolation is off, so a prepared
	// configuration fails loudly here rather than at the moment the switch is
	// flipped in production.
	scopes := make(map[string]scopeConfig, len(decoded.Scopes))
	for rawScope, scope := range decoded.Scopes {
		normalizedScope := normalizeCallerScope(rawScope)
		if normalizedScope == "" {
			return fmt.Errorf("scope key is required and must be a caller_scope digest")
		}
		if _, duplicate := scopes[normalizedScope]; duplicate {
			return fmt.Errorf("duplicate scope %q", normalizedScope)
		}
		scopeRules, errScope := normalizeRuleSet("scope "+normalizedScope+" model", scope.Rules)
		if errScope != nil {
			return errScope
		}
		scope.Rules = scopeRules
		scopes[normalizedScope] = scope
	}
	config.Scopes = scopes

	policy, errPolicy := normalizeSessionPolicy(decoded)
	if errPolicy != nil {
		return errPolicy
	}

	p.mu.Lock()
	p.config = config
	p.session = policy
	p.groupCurrent = make(map[string]map[string]int64)
	p.credentialCursors = make(map[string]map[string]int)
	// Bindings describe choices made under the previous rule set; a reconfigure
	// may have renamed or removed the stage they refer to, so start clean.
	p.sessionBindings = make(map[string]sessionBinding)
	p.mu.Unlock()
	return nil
}

// normalizeRuleSet validates and canonicalizes one rule table, and expands each
// rule's `models:` list into real entries.
//
// The scope label is only used to make error messages point at the rule table
// that actually contains the mistake: a global table and a scope table can both
// declare a bad stage, and "model %q ..." alone would not say which.
func normalizeRuleSet(kind string, raw map[string]ruleConfig) (map[string]ruleConfig, error) {
	rules := make(map[string]ruleConfig, len(raw))
	for model, rule := range raw {
		normalizedModel := strings.TrimSpace(model)
		if normalizedModel == "" {
			return nil, fmt.Errorf("%s rule ID is required", kind)
		}
		if _, duplicate := rules[normalizedModel]; duplicate {
			return nil, fmt.Errorf("duplicate %s rule %q", kind, normalizedModel)
		}

		rule.Strategy = strings.ToLower(strings.TrimSpace(rule.Strategy))
		switch rule.Strategy {
		case strategyFillFirst, strategyRoundRobin, strategyProviderWeightedRoundRobin:
		case strategyStaged:
			normalizedStages, errStages := normalizeStages(normalizedModel, rule.Stages)
			if errStages != nil {
				return nil, errStages
			}
			rule.Stages = normalizedStages
		default:
			return nil, fmt.Errorf("%s %q has unsupported strategy %q", kind, normalizedModel, rule.Strategy)
		}

		rule.Unlisted = strings.ToLower(strings.TrimSpace(rule.Unlisted))
		switch rule.Unlisted {
		case "", unlistedStrict:
			rule.Unlisted = unlistedStrict
		case unlistedExclude:
		default:
			return nil, fmt.Errorf("%s %q has unsupported unlisted mode %q", kind, normalizedModel, rule.Unlisted)
		}

		rule.ProviderGroupBy = strings.ToLower(strings.TrimSpace(rule.ProviderGroupBy))
		switch rule.ProviderGroupBy {
		case "", providerGroupByProvider:
			rule.ProviderGroupBy = providerGroupByProvider
		case providerGroupByBaseURL:
		default:
			return nil, fmt.Errorf("%s %q has unsupported provider group %q", kind, normalizedModel, rule.ProviderGroupBy)
		}

		normalizedWeights := make(map[string]int64, len(rule.ProviderWeights))
		for provider, weight := range rule.ProviderWeights {
			normalizedProvider := normalizeGroupKey(rule.ProviderGroupBy, provider)
			if normalizedProvider == "" {
				return nil, fmt.Errorf("%s %q has an empty provider weight key", kind, normalizedModel)
			}
			if weight < 0 {
				return nil, fmt.Errorf("%s %q provider %q has negative weight", kind, normalizedModel, normalizedProvider)
			}
			if weight > maxProviderWeight {
				return nil, fmt.Errorf("%s %q provider %q weight exceeds %d", kind, normalizedModel, normalizedProvider, maxProviderWeight)
			}
			if _, duplicate := normalizedWeights[normalizedProvider]; duplicate {
				return nil, fmt.Errorf("%s %q has duplicate provider weight %q", kind, normalizedModel, normalizedProvider)
			}
			normalizedWeights[normalizedProvider] = weight
		}
		rule.ProviderWeights = normalizedWeights
		rules[normalizedModel] = rule
	}

	if err := expandSharedModels(rules); err != nil {
		return nil, err
	}
	return rules, nil
}

// normalizeCallerScope canonicalizes a scope key and rejects anything that is
// not shaped like the digest the host publishes.
//
// A caller scope is a sha256 hex digest. Lowercasing is the only normalization
// applied, so an operator who pastes an upper-case digest still matches; a key
// that is not 64 hex characters is rejected outright rather than accepted and
// silently never matched, because "my isolation does nothing" is the worst
// possible failure mode for a feature whose entire job is to keep callers apart.
func normalizeCallerScope(value string) string {
	trimmed := strings.ToLower(strings.TrimSpace(value))
	if len(trimmed) != 64 {
		return ""
	}
	for _, r := range trimmed {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return ""
		}
	}
	return trimmed
}

// expandSharedModels turns each rule's `models:` list into real rule entries that
// share the rule's ladder. The scheduler looks rules up by the exact string the
// client requested, so an alias and its upstream name are two different keys that
// must both resolve; listing them once under `models` is how an operator avoids
// maintaining the same ladder twice.
//
// Cursors are keyed by model, so the shared entries deliberately get their own
// rotation position: two aliases pointing at one ladder are two traffic streams,
// and merging their cursors would make their combined order depend on which alias
// happened to be called first.
func expandSharedModels(rules map[string]ruleConfig) error {
	type sharedEntry struct {
		owner string
		model string
	}
	var additions []sharedEntry

	for owner, rule := range rules {
		seen := make(map[string]bool, len(rule.Models))
		for _, raw := range rule.Models {
			model := strings.TrimSpace(raw)
			if model == "" {
				return fmt.Errorf("model %q has an empty entry in its models list", owner)
			}
			if model == owner {
				// Naming the rule's own key is redundant, not an error: the
				// panel writes the full set back, which includes it.
				continue
			}
			if seen[model] {
				return fmt.Errorf("model %q lists %q twice", owner, model)
			}
			seen[model] = true
			if _, exists := rules[model]; exists {
				return fmt.Errorf("model %q is both a rule of its own and listed under model %q", model, owner)
			}
			additions = append(additions, sharedEntry{owner: owner, model: model})
		}
	}

	for _, entry := range additions {
		shared := rules[entry.owner]
		shared.Models = nil
		shared.sharedFrom = entry.owner
		rules[entry.model] = shared
	}
	return nil
}

// unlisted decides one thing only: what happens when a ladder can produce no
// account at all, because every account it names is unavailable. It is the last
// resort, not a way to widen the ladder.
//
//	strict (default) refuse the pick, so nothing outside the ladder is ever used
//	exclude          hand back to the host's built-in selector
//
// strict is the default because "exclude" alone could not hold a whitelist: a
// hand-back is not a neutral no-op. The built-in selector then chooses from the
// same candidate pool, so it can route to exactly the credential the operator
// never named -- and with session affinity on, from every priority tier rather
// than just the top one.
//
// There is deliberately no third mode here. "Spill into everything else" is
// already expressible by naming the remaining accounts in the final stage, and
// that is the better spelling: the fallback pool stays visible in the ladder
// instead of being implied by a flag, and it can be weighted like any other
// stage. A mode that silently appends every unlisted candidate would also make
// the account list stop describing the whole pool, which is exactly the
// ambiguity this setting exists to remove.
const (
	unlistedStrict  = "strict"
	unlistedExclude = "exclude"
)

// normalizeStages validates and canonicalizes a staged ladder. Every stage has to
// name at least one account with a usable weight, because a stage that can never
// select anything is a configuration mistake that would otherwise only show up as
// unexplained failover much later.
func normalizeStages(model string, stages []stageConfig) ([]stageConfig, error) {
	if len(stages) == 0 {
		return nil, fmt.Errorf("model %q uses strategy %q but declares no stages", model, strategyStaged)
	}

	out := make([]stageConfig, 0, len(stages))
	seenStageNames := make(map[string]bool, len(stages))
	// An account may appear in one stage only. Repeating it would make the
	// ladder ambiguous: the pick would depend on which stage happened to be
	// reached first, which is exactly what the operator is trying to control.
	seenAccounts := make(map[string]string)

	for index, stage := range stages {
		normalized, errStage := normalizeStage(model, index, stage, seenStageNames, seenAccounts)
		if errStage != nil {
			return nil, errStage
		}
		out = append(out, normalized)
	}
	return out, nil
}

func normalizeStage(
	model string,
	index int,
	stage stageConfig,
	seenStageNames map[string]bool,
	seenAccounts map[string]string,
) (stageConfig, error) {
	name := strings.TrimSpace(stage.Name)
	if name == "" {
		name = fmt.Sprintf("%s-%d", defaultStageName, index+1)
	}
	if seenStageNames[name] {
		return stageConfig{}, fmt.Errorf("model %q has duplicate stage name %q", model, name)
	}
	seenStageNames[name] = true
	stage.Name = name

	// An empty mode means "first": the common case is a ladder of single
	// accounts, and demanding an explicit mode for each would be noise.
	rawMode := strings.ToLower(strings.TrimSpace(stage.Mode))
	switch rawMode {
	case "", stageModeFirst:
		stage.Mode = stageModeFirst
	case stageModeWeightedRoundRobin, stageModeRoundRobin:
		stage.Mode = stageModeWeightedRoundRobin
	default:
		return stageConfig{}, fmt.Errorf("model %q stage %q has unsupported mode %q", model, name, stage.Mode)
	}

	if len(stage.Accounts) == 0 && len(stage.Weights) == 0 {
		return stageConfig{}, fmt.Errorf("model %q stage %q lists no accounts", model, name)
	}

	accounts := make([]string, 0, len(stage.Accounts))
	for _, raw := range stage.Accounts {
		account := strings.TrimSpace(raw)
		if account == "" {
			return stageConfig{}, fmt.Errorf("model %q stage %q has an empty account", model, name)
		}
		if previous, duplicate := seenAccounts[account]; duplicate {
			return stageConfig{}, fmt.Errorf("model %q lists account %q in both stage %q and stage %q", model, account, previous, name)
		}
		seenAccounts[account] = name
		accounts = append(accounts, account)
	}
	stage.Accounts = accounts

	weights := make(map[string]int64, len(stage.Weights))
	if stage.Mode == stageModeFirst && len(stage.Weights) > 0 {
		// Weights describe how to spread picks; a "first" stage always takes
		// the same account, so weights there would be silently inert.
		return stageConfig{}, fmt.Errorf("model %q stage %q sets weights but its mode is %q", model, name, stageModeFirst)
	}
	for account, weight := range stage.Weights {
		trimmed := strings.TrimSpace(account)
		if trimmed == "" {
			return stageConfig{}, fmt.Errorf("model %q stage %q has an empty weight key", model, name)
		}
		if weight < 0 {
			return stageConfig{}, fmt.Errorf("model %q stage %q account %q has negative weight", model, name, trimmed)
		}
		if weight > maxProviderWeight {
			return stageConfig{}, fmt.Errorf("model %q stage %q account %q weight exceeds %d", model, name, trimmed, maxProviderWeight)
		}
		if _, known := seenAccounts[trimmed]; !known {
			// A weight for an account nobody listed is a typo, and silently
			// ignoring it would make the weight look applied when it is not.
			return stageConfig{}, fmt.Errorf("model %q stage %q weights account %q, which it does not list", model, name, trimmed)
		}
		weights[trimmed] = weight
	}
	if len(weights) > 0 {
		stage.Weights = weights
	} else {
		stage.Weights = nil
	}
	return stage, nil
}

func (p *schedulerPlugin) Pick(request pluginapi.SchedulerPickRequest) pluginapi.SchedulerPickResponse {
	model := strings.TrimSpace(request.Model)
	// The host hands schedulers the request headers, which is the only place a
	// session identity is available here (the body is not passed). Empty means
	// the client sent no session header: the stage then rotates as before.
	session := sessionKey(request.Options.Headers)
	scope := p.effectiveScope(request.Options.Metadata)

	p.mu.Lock()
	defer p.mu.Unlock()

	rule, matched := p.lookupRule(scope, model)
	if !matched {
		return pluginapi.SchedulerPickResponse{Handled: false}
	}

	// Cursors and session bindings are keyed by this, not by the bare model, so
	// two callers running different ladders over the same model name keep
	// independent rotation positions and cannot inherit each other's stickiness.
	key := cursorKey(scope, model)

	switch rule.Strategy {
	case strategyFillFirst, strategyRoundRobin:
		return pluginapi.SchedulerPickResponse{
			DelegateBuiltin: rule.Strategy,
			Handled:         true,
		}
	case strategyProviderWeightedRoundRobin:
		return p.pickProviderWeightedLocked(key, rule, request.Candidates)
	case strategyStaged:
		return p.pickStagedLocked(key, model, rule, request.Candidates, session, scope)
	default:
		return pluginapi.SchedulerPickResponse{Handled: false}
	}
}

// effectiveScope returns the caller scope this request should be isolated by,
// or "" when the request must use the global rules.
//
// Three things have to be true before a scope applies, and each one is a
// deliberate decision rather than a shortcut:
//
//   - isolation is switched on. With it off, a scope is never consulted, so
//     staging a configuration cannot change live routing;
//   - the host published a caller scope. An unauthenticated or unidentified
//     caller has none, and inventing one would mean guessing an identity;
//   - that scope actually has a rule table. A caller with no entry of its own
//     is simply a caller using the global rules, which is how a key is added
//     without having to write a rule for every model it may call.
func (p *schedulerPlugin) effectiveScope(metadata map[string]any) string {
	if !p.config.ScopeIsolation || len(p.config.Scopes) == 0 {
		return ""
	}
	raw, _ := metadata[callerScopeMetadataKey].(string)
	scope := normalizeCallerScope(raw)
	if scope == "" {
		return ""
	}
	if _, exists := p.config.Scopes[scope]; !exists {
		return ""
	}
	return scope
}

// lookupRule resolves the rule for one caller and model.
//
// A scope rule wins over the global rule of the same name, and a model the scope
// does not mention falls back to the global rule. That fallback is what makes
// partial isolation expressible: a caller can take over the two models it cares
// about without having to restate every other ladder it happens to share.
//
// The caller must hold p.mu: this reads p.config.
func (p *schedulerPlugin) lookupRule(scope, model string) (ruleConfig, bool) {
	if scope != "" {
		if rule, exists := p.config.Scopes[scope].Rules[model]; exists {
			return rule, true
		}
	}
	rule, exists := p.config.Rules[model]
	return rule, exists
}

// cursorKey namespaces a model's rotation state by caller scope.
//
// An empty scope yields the bare model, which is exactly the key the plugin used
// before scopes existed -- so switching isolation off, or running a caller with
// no scope of its own, keeps the same cursor state as before.
func cursorKey(scope, model string) string {
	if scope == "" {
		return model
	}
	return scope + scopeKeySeparator + model
}

// pickStagedLocked walks the ladder and takes the first stage that still has a
// usable account. The host has already removed cooling, disabled and
// quota-exhausted credentials from Candidates, so "this account is spent" and
// "advance to the next stage" are the same event: no quota API is needed here.
// stagedExhausted decides what to answer when no stage of a ladder can produce an
// account. It is the difference between "a ladder is a preference" and "a ladder
// is a whitelist", so the rule picks it rather than the code:
//
//	strict  refuse, so nothing outside the ladder is ever used. The host treats
//	        Reject as terminal -- the error carries no HTTP status, so it is not
//	        in the retryable set and selection stops instead of looping.
//	exclude hand back to the built-in selector, which may then pick an account no
//	        stage named.
//
// The candidates being empty is not the same situation as every ladder account
// being spent, but the operator's intent is the same either way: they named the
// accounts this model may use, and none of them can serve it. Both go through
// here so a strict ladder cannot be bypassed by the host simply offering fewer
// candidates.
// The empty string is the documented default for unlisted, and it has to resolve
// to strict here rather than only in normalize(). A rule that never went through
// normalize reaches this point with Unlisted == "": the panel's probe synthesizes
// a rule for a model that has no saved entry yet, just to preview the strategy.
// Reading "" as anything other than strict made the preview disagree with the
// saved result -- it showed a hand-back where saving the same rule produces a
// refusal, which is the opposite of what the operator is about to get.
func unlistedMode(rule ruleConfig) string {
	if rule.Unlisted == "" {
		return unlistedStrict
	}
	return rule.Unlisted
}

func stagedExhausted(model string, rule ruleConfig) pluginapi.SchedulerPickResponse {
	if unlistedMode(rule) == unlistedStrict {
		return pluginapi.SchedulerPickResponse{
			Handled:      true,
			Reject:       true,
			RejectCode:   "auth_unavailable",
			RejectReason: fmt.Sprintf("model %q: no account in the staged ladder is available, and unlisted is strict", model),
		}
	}
	return pluginapi.SchedulerPickResponse{Handled: false}
}

// pickStagedLocked walks the ladder and takes the first stage that still has a
// usable account. The host has already removed cooling, disabled and
// quota-exhausted credentials from Candidates, so "this account is spent" and
// "advance to the next stage" are the same event: no quota API is needed here.
//
// key namespaces cursor state and session bindings (see cursorKey); model is the
// client-visible name, used only for the rejection message so an operator can
// tell which model refused. They differ whenever a caller scope is in play, and
// collapsing them would either share rotation state across isolated callers or
// print a digest in the error.
func (p *schedulerPlugin) pickStagedLocked(
	key string,
	model string,
	rule ruleConfig,
	candidates []pluginapi.SchedulerAuthCandidate,
	session string,
	scope string,
) pluginapi.SchedulerPickResponse {
	available := make(map[string]pluginapi.SchedulerAuthCandidate, len(candidates))
	for _, candidate := range candidates {
		id := strings.TrimSpace(candidate.ID)
		if id == "" {
			continue
		}
		if _, exists := available[id]; !exists {
			available[id] = candidate
		}
	}
	if len(available) == 0 {
		return stagedExhausted(model, rule)
	}

	// Session stickiness is checked before the ladder is walked, and covers the
	// whole ladder rather than one stage: a session pinned to an account the host
	// is still offering keeps using it, even when the ladder would now reach that
	// account by a different stage. See session_affinity.go for why per-stage
	// binding was not enough.
	if p.session.enabled {
		if bound := p.boundAuth(session, model, candidates, ladderAccounts(rule), p.session.ttl, scope); bound != "" {
			return pluginapi.SchedulerPickResponse{AuthID: bound, Handled: true}
		}
	}

	stages := rule.Stages
	for _, stage := range stages {
		pool := stagePool(stage, available)
		if len(pool) == 0 {
			continue
		}
		selected := p.selectFromStage(key, stage, pool)
		if selected == "" {
			continue
		}
		if p.session.enabled {
			p.bindSession(session, model, stage.Name, selected, p.session.ttl, scope)
		}
		return pluginapi.SchedulerPickResponse{AuthID: selected, Handled: true}
	}

	return stagedExhausted(model, rule)
}

// ladderAccounts is the set of accounts this rule may use, across every stage.
// A session binding is only honoured for an account in this set, so stickiness
// can never widen a strict ladder beyond what the operator listed.
func ladderAccounts(rule ruleConfig) map[string]bool {
	out := make(map[string]bool)
	for _, stage := range rule.Stages {
		for _, account := range stage.Accounts {
			if id := strings.TrimSpace(account); id != "" {
				out[id] = true
			}
		}
	}
	return out
}

// stagePool returns the candidates of a stage that are actually available,
// ordered by the stage's account list so "first" means the operator's first.
// Every credential a ladder may use is named by one of its stages, so there is
// nothing to append here: the account list is the whole pool.
func stagePool(
	stage stageConfig,
	available map[string]pluginapi.SchedulerAuthCandidate,
) []pluginapi.SchedulerAuthCandidate {
	pool := make([]pluginapi.SchedulerAuthCandidate, 0, len(stage.Accounts))
	for _, account := range stage.Accounts {
		if candidate, ok := available[account]; ok {
			pool = append(pool, candidate)
		}
	}
	return pool
}

// selectFromStage picks within one stage. "first" always takes the head of the
// pool, which is what burns an account until the host withdraws it.
func (p *schedulerPlugin) selectFromStage(
	key string,
	stage stageConfig,
	pool []pluginapi.SchedulerAuthCandidate,
) string {
	if stage.Mode == stageModeFirst {
		return pool[0].ID
	}

	// Cursors are keyed per rule key and stage so two models sharing an account
	// pool do not perturb each other's rotation.
	cursors := p.credentialCursors[key]
	if cursors == nil {
		cursors = make(map[string]int)
		p.credentialCursors[key] = cursors
	}
	if len(stage.Weights) == 0 {
		cursor := cursors[stage.Name]
		selected := pool[cursor%len(pool)]
		cursors[stage.Name] = cursor + 1
		return selected.ID
	}

	weightPrefix := stage.Name + "/"
	current := p.groupCurrent[key]
	if current == nil {
		current = make(map[string]int64)
		p.groupCurrent[key] = current
	}
	active := make(map[string]bool, len(pool))
	var totalWeight int64
	for _, candidate := range pool {
		weight := stageWeight(stage.Weights, candidate.ID)
		if weight <= 0 {
			continue
		}
		key := weightPrefix + candidate.ID
		active[key] = true
		current[key] += weight
		totalWeight += weight
	}
	for key := range current {
		if strings.HasPrefix(key, weightPrefix) && !active[key] {
			delete(current, key)
		}
	}

	selected := ""
	var selectedCurrent int64
	for _, candidate := range pool {
		key := weightPrefix + candidate.ID
		if !active[key] {
			continue
		}
		if selected == "" || current[key] > selectedCurrent {
			selected = candidate.ID
			selectedCurrent = current[key]
		}
	}
	if selected == "" {
		return ""
	}
	current[weightPrefix+selected] -= totalWeight
	return selected
}

func stageWeight(weights map[string]int64, id string) int64 {
	if weight, exists := weights[id]; exists {
		return weight
	}
	return 1
}

// key namespaces cursor state (see cursorKey); this strategy never reports a
// model name, so it needs no separate display name.
func (p *schedulerPlugin) pickProviderWeightedLocked(
	key string,
	rule ruleConfig,
	candidates []pluginapi.SchedulerAuthCandidate,
) pluginapi.SchedulerPickResponse {
	if len(candidates) == 0 {
		return pluginapi.SchedulerPickResponse{Handled: false}
	}

	bestPriority := 0
	hasEligible := false
	for _, candidate := range candidates {
		group := candidateGroup(rule, candidate)
		if !eligibleCandidate(rule, candidate, group) {
			continue
		}
		if !hasEligible || candidate.Priority > bestPriority {
			bestPriority = candidate.Priority
			hasEligible = true
		}
	}
	if !hasEligible {
		return pluginapi.SchedulerPickResponse{Handled: false}
	}

	byGroup := make(map[string][]pluginapi.SchedulerAuthCandidate)
	for _, candidate := range candidates {
		group := candidateGroup(rule, candidate)
		if candidate.Priority != bestPriority || !eligibleCandidate(rule, candidate, group) {
			continue
		}
		byGroup[group] = append(byGroup[group], candidate)
	}
	if len(byGroup) == 0 {
		return pluginapi.SchedulerPickResponse{Handled: false}
	}

	groups := make([]string, 0, len(byGroup))
	for group := range byGroup {
		groups = append(groups, group)
	}
	sort.Strings(groups)
	for _, group := range groups {
		sort.Slice(byGroup[group], func(i, j int) bool {
			return byGroup[group][i].ID < byGroup[group][j].ID
		})
	}

	current := p.groupCurrent[key]
	if current == nil {
		current = make(map[string]int64)
		p.groupCurrent[key] = current
	}
	for group := range current {
		if _, active := byGroup[group]; !active {
			delete(current, group)
		}
	}

	selectedGroup := ""
	var selectedCurrent int64
	var totalWeight int64
	for _, group := range groups {
		weight := groupWeight(rule, group)
		current[group] += weight
		totalWeight += weight
		if selectedGroup == "" || current[group] > selectedCurrent {
			selectedGroup = group
			selectedCurrent = current[group]
		}
	}
	current[selectedGroup] -= totalWeight

	groupCursors := p.credentialCursors[key]
	if groupCursors == nil {
		groupCursors = make(map[string]int)
		p.credentialCursors[key] = groupCursors
	}
	groupCandidates := byGroup[selectedGroup]
	cursor := groupCursors[selectedGroup] % len(groupCandidates)
	selected := groupCandidates[cursor]
	groupCursors[selectedGroup] = cursor + 1

	return pluginapi.SchedulerPickResponse{AuthID: selected.ID, Handled: true}
}

func candidateGroup(rule ruleConfig, candidate pluginapi.SchedulerAuthCandidate) string {
	provider := normalizeGroupKey(providerGroupByProvider, candidate.Provider)
	if rule.ProviderGroupBy != providerGroupByBaseURL {
		return provider
	}
	baseURL := normalizeGroupKey(providerGroupByBaseURL, candidate.Attributes["base_url"])
	if baseURL != "" {
		return baseURL
	}
	return provider
}

func normalizeGroupKey(groupBy, value string) string {
	trimmed := strings.TrimSpace(value)
	if groupBy != providerGroupByBaseURL {
		return strings.ToLower(trimmed)
	}
	return normalizeBaseURL(trimmed)
}

func normalizeBaseURL(value string) string {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return value
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	parsed.Host = strings.ToLower(parsed.Host)
	return parsed.String()
}

func eligibleCandidate(
	rule ruleConfig,
	candidate pluginapi.SchedulerAuthCandidate,
	group string,
) bool {
	return group != "" && strings.TrimSpace(candidate.ID) != "" && groupWeight(rule, group) > 0
}

func groupWeight(rule ruleConfig, group string) int64 {
	if weight, exists := rule.ProviderWeights[group]; exists {
		return weight
	}
	return 1
}

// -----------------------------------------------------------------------------
// Panel support: read-only snapshots and offline probing
// -----------------------------------------------------------------------------

// stageSnapshot is the panel-facing view of one stage. Accounts are reported in
// the configured order because that order is the ladder's whole meaning.
type stageSnapshot struct {
	Name     string           `json:"name"`
	Mode     string           `json:"mode"`
	Accounts []string         `json:"accounts,omitempty"`
	Weights  map[string]int64 `json:"weights,omitempty"`
}

// ruleSnapshot is the panel-facing view of one configured rule. It mirrors the
// configuration rather than any live cursor, because the panel exists to answer
// "what is configured" before it answers "what would happen".
type ruleSnapshot struct {
	Model           string           `json:"model"`
	Strategy        string           `json:"strategy"`
	ProviderGroupBy string           `json:"provider_group_by,omitempty"`
	ProviderWeights map[string]int64 `json:"provider_weights,omitempty"`
	Stages          []stageSnapshot  `json:"stages,omitempty"`
	Unlisted        string           `json:"unlisted,omitempty"`
	// Owned reports whether this row is the rule an operator wrote, as opposed
	// to an alias expanded from another rule's models list.
	Owned bool `json:"owned"`
	// SharedWith lists every model ID that resolves to this same ladder. The
	// panel edits one row per ladder, so it needs the whole set to write back.
	SharedWith []string `json:"shared_with,omitempty"`
}

// snapshots returns every configured rule, sorted by model ID so the panel has a
// stable order to render. Aliases expanded from a models list are reported with
// their owner in SharedWith, which is what lets the panel show one editable row
// per ladder instead of one row per alias.
// sessionSnapshot is the read-only view of the global session switches.
type sessionSnapshot struct {
	Enabled bool
	TTL     string
}

// scopeSnapshot is the read-only view of one caller scope's rule set. The panel
// renders it the same way it renders global rules, so a scope is just another
// row group rather than a separate concept.
type scopeSnapshot struct {
	// Scope is the caller_scope digest this table is keyed by. It is a digest,
	// never a credential, so reporting it is safe.
	Scope string         `json:"scope"`
	Label string         `json:"label,omitempty"`
	Rules []ruleSnapshot `json:"rules"`
}

// scopeSnapshotsLocked mirrors snapshotsLocked for every scope, sorted by scope
// digest so the panel has a stable order.
//
// The caller must hold p.mu.
func (p *schedulerPlugin) scopeSnapshotsLocked() []scopeSnapshot {
	if len(p.config.Scopes) == 0 {
		return nil
	}
	out := make([]scopeSnapshot, 0, len(p.config.Scopes))
	for scope, cfg := range p.config.Scopes {
		out = append(out, scopeSnapshot{
			Scope: scope,
			Label: cfg.Label,
			Rules: ruleSnapshotsFrom(cfg.Rules),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Scope < out[j].Scope })
	return out
}

// snapshotWithSession returns the rules, the session switches and the scope
// tables from a single lock acquisition, so they cannot disagree in one
// response.
func (p *schedulerPlugin) snapshotWithSession() ([]ruleSnapshot, sessionSnapshot, []scopeSnapshot, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.snapshotsLocked(), sessionSnapshot{
		Enabled: p.session.enabled,
		TTL:     p.session.ttl.String(),
	}, p.scopeSnapshotsLocked(), p.config.ScopeIsolation
}

func (p *schedulerPlugin) snapshots() []ruleSnapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.snapshotsLocked()
}

func (p *schedulerPlugin) snapshotsLocked() []ruleSnapshot {
	return ruleSnapshotsFrom(p.config.Rules)
}

// ruleSnapshotsFrom renders one rule table. Global and scope tables go through
// the same function so a scope row can never drift from a global row in shape.
func ruleSnapshotsFrom(rules map[string]ruleConfig) []ruleSnapshot {
	// Group the expanded aliases by the rule they came from first, so each row
	// can carry its complete set without a second pass over the rules.
	shared := make(map[string][]string)
	for model, rule := range rules {
		if rule.sharedFrom != "" {
			shared[rule.sharedFrom] = append(shared[rule.sharedFrom], model)
		}
	}
	for owner := range shared {
		sort.Strings(shared[owner])
	}

	out := make([]ruleSnapshot, 0, len(rules))
	for model, rule := range rules {
		if rule.sharedFrom != "" {
			continue
		}
		out = append(out, ruleSnapshot{
			Model:           model,
			Strategy:        rule.Strategy,
			ProviderGroupBy: rule.ProviderGroupBy,
			ProviderWeights: cloneWeights(rule.ProviderWeights),
			Stages:          cloneStages(rule.Stages),
			Unlisted:        rule.Unlisted,
			Owned:           true,
			SharedWith:      shared[model],
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Model < out[j].Model })
	return out
}

func cloneStages(src []stageConfig) []stageSnapshot {
	if len(src) == 0 {
		return nil
	}
	out := make([]stageSnapshot, 0, len(src))
	for _, stage := range src {
		out = append(out, stageSnapshot{
			Name:     stage.Name,
			Mode:     stage.Mode,
			Accounts: append([]string(nil), stage.Accounts...),
			Weights:  cloneWeights(stage.Weights),
		})
	}
	return out
}

func cloneWeights(src map[string]int64) map[string]int64 {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]int64, len(src))
	for key, value := range src {
		out[key] = value
	}
	return out
}

// probeStep is one simulated pick. A step is either a concrete credential, a
// delegation back to a built-in scheduler, or a refusal to handle the request.
type probeStep struct {
	Index           int    `json:"index"`
	Handled         bool   `json:"handled"`
	AuthID          string `json:"auth_id,omitempty"`
	DelegateBuiltin string `json:"delegate_builtin,omitempty"`
	// Reject records that a strict ladder refused the pick. Without it the panel
	// would render a rejection as an empty step, which reads the same as "the
	// plugin had nothing to say" -- the opposite of what happened.
	Reject       bool   `json:"reject,omitempty"`
	RejectReason string `json:"reject_reason,omitempty"`
}

// probe replays a rule against a candidate set on a throwaway instance, so the
// panel can show what the scheduler would pick without advancing the cursors the
// live traffic depends on. strategy optionally overrides the configured one for
// the probed model, which is what makes "try another strategy" possible before
// anything is saved.
func (p *schedulerPlugin) probe(
	model string,
	strategy string,
	candidates []pluginapi.SchedulerAuthCandidate,
	iterations int,
) []probeStep {
	probeCfg := p.configSnapshot()
	trimmedModel := strings.TrimSpace(model)
	if override := strings.ToLower(strings.TrimSpace(strategy)); override != "" {
		rule := probeCfg.Rules[trimmedModel]
		rule.Strategy = override
		probeCfg.Rules[trimmedModel] = rule
	}

	run := newSchedulerPlugin()
	run.config = probeCfg

	steps := make([]probeStep, 0, iterations)
	for index := 0; index < iterations; index++ {
		response := run.Pick(pluginapi.SchedulerPickRequest{
			Model:      trimmedModel,
			Candidates: candidates,
		})
		steps = append(steps, probeStep{
			Index:           index,
			Handled:         response.Handled,
			AuthID:          response.AuthID,
			DelegateBuiltin: response.DelegateBuiltin,
			Reject:          response.Reject,
			RejectReason:    response.RejectReason,
		})
	}
	return steps
}

// configSnapshot copies the current rules so a probe never shares map storage
// with the live configuration.
func (p *schedulerPlugin) configSnapshot() pluginConfig {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := pluginConfig{Rules: make(map[string]ruleConfig, len(p.config.Rules))}
	for model, rule := range p.config.Rules {
		rule.ProviderWeights = cloneWeights(rule.ProviderWeights)
		// Stages has to be copied too: a probe must not be able to observe a
		// reconfigure midway through, and the probe's own copy must not write
		// back into the live rule.
		rule.Stages = cloneStageConfigs(rule.Stages)
		out.Rules[model] = rule
	}
	return out
}

func cloneStageConfigs(src []stageConfig) []stageConfig {
	if len(src) == 0 {
		return nil
	}
	out := make([]stageConfig, 0, len(src))
	for _, stage := range src {
		stage.Accounts = append([]string(nil), stage.Accounts...)
		stage.Weights = cloneWeights(stage.Weights)
		out = append(out, stage)
	}
	return out
}
