package main

import (
	"strings"
	"testing"

	"example.com/omni/plugin"
)

// TestLoadChatConfigFrom_Defaults pins the documented dev defaults: the
// OpenCode Go endpoint, its model, the user agent, the session header
// and the 600-second turn bound.
func TestLoadChatConfigFrom_Defaults(t *testing.T) {
	cfg, reason := loadChatConfigFrom(map[string]string{}, map[string]string{"CHAT_API_KEY": "k"})
	if reason != "" {
		t.Fatalf("reason = %q", reason)
	}
	if cfg.Endpoint != defaultEndpoint {
		t.Errorf("endpoint = %q", cfg.Endpoint)
	}
	if cfg.Provider != "openai" || cfg.Default.Endpoint != defaultChatEndpoint || cfg.Default.Model != defaultChatModel {
		t.Errorf("backend = %+v", cfg)
	}
	if cfg.UserAgent != "omni-chat-plugin/"+chatVersion {
		t.Errorf("user agent = %q", cfg.UserAgent)
	}
	if cfg.Default.SessionHeader != defaultSessionHeader {
		t.Errorf("session header = %q", cfg.Default.SessionHeader)
	}
	if cfg.TurnTimeoutSecs != 600 {
		t.Errorf("timeout = %d", cfg.TurnTimeoutSecs)
	}
	if cfg.Default.APIKey != "k" {
		t.Errorf("key = %q", cfg.Default.APIKey)
	}
}

// TestLoadChatConfigFrom_Faults pins the needs-configuration gate: no
// endpoint or model registers unconfigured, and so does an unknown
// provider or a non-positive timeout.
func TestLoadChatConfigFrom_Faults(t *testing.T) {
	secrets := map[string]string{"CHAT_API_KEY": "k"}
	cleared := map[string]string{"CHAT_ENDPOINT": "", "CHAT_MODEL": ""}
	if _, reason := loadChatConfigFrom(cleared, secrets); reason == "" {
		t.Error("cleared endpoint/model passes")
	}
	bogus := map[string]string{"CHAT_PROVIDER": "smoke"}
	if _, reason := loadChatConfigFrom(bogus, secrets); reason == "" {
		t.Error("unknown provider passes")
	}
	zero := map[string]string{"CHAT_TURN_TIMEOUT_SECS": "0"}
	if _, reason := loadChatConfigFrom(zero, secrets); reason == "" {
		t.Error("zero timeout passes")
	}
}

// TestLoadChatConfigFrom_EmptyKeyIsNotAFault pins the optional key: a
// default seat pointed at a local model server has no key, and a key in
// the ini file is ignored rather than used.
func TestLoadChatConfigFrom_EmptyKeyIsNotAFault(t *testing.T) {
	cfg, reason := loadChatConfigFrom(map[string]string{"CHAT_ENDPOINT": "http://127.0.0.1:11434/v1"}, map[string]string{})
	if reason != "" {
		t.Fatalf("empty key reason = %q, want none", reason)
	}
	if cfg.Default.APIKey != "" {
		t.Errorf("key = %q, want empty", cfg.Default.APIKey)
	}
	smuggled := map[string]string{"CHAT_API_KEY": "from-ini", "CHAT_STRONG_API_KEY": "from-ini"}
	cfg, reason = loadChatConfigFrom(smuggled, map[string]string{})
	if reason != "" {
		t.Fatalf("reason = %q", reason)
	}
	if cfg.Default.APIKey != "" || cfg.Strong.APIKey != "" {
		t.Errorf("keys = %q/%q, want the ini values ignored", cfg.Default.APIKey, cfg.Strong.APIKey)
	}
}

// TestDeclareValues_MatchIniSchema pins the schema against the values map
// in both directions: every schema field the shipped ini declares has a
// live value, and no value names a field the schema does not declare.
// Either drift would silently ignore a plugins-page save.
func TestDeclareValues_MatchIniSchema(t *testing.T) {
	fields, err := configSchema()
	if err != nil {
		t.Fatalf("configSchema: %v", err)
	}
	cfg, _ := loadChatConfigFrom(map[string]string{}, map[string]string{"CHAT_API_KEY": "k"})
	values := declareValues(cfg)
	for _, f := range fields {
		if _, ok := values[f.Name]; !ok {
			t.Errorf("schema field %q has no declareValues entry", f.Name)
		}
	}
	known := map[string]bool{}
	for _, f := range fields {
		known[f.Name] = true
	}
	for name := range values {
		if !known[name] {
			t.Errorf("declareValues entry %q names no schema field", name)
		}
	}
	var names []string
	for _, f := range fields {
		names = append(names, f.Name)
	}
	joined := "," + strings.Join(names, ",") + ","
	for _, want := range []string{"CHAT_PROVIDER", "CHAT_ENDPOINT", "CHAT_MODEL", "CHAT_MODELS", "CHAT_USER_AGENT", "CHAT_SESSION_HEADER", "CHAT_SYSTEM_PROMPT", "CHAT_INPUT_PRICE_PER_MILLION", "CHAT_OUTPUT_PRICE_PER_MILLION", "CHAT_TURN_TIMEOUT_SECS", "CHAT_API_KEY",
		"CHAT_CACHED_INPUT_PRICE_PER_MILLION", "CHAT_STRONG_ENDPOINT", "CHAT_STRONG_MODEL", "CHAT_STRONG_SESSION_HEADER",
		"CHAT_STRONG_INPUT_PRICE_PER_MILLION", "CHAT_STRONG_CACHED_INPUT_PRICE_PER_MILLION", "CHAT_STRONG_OUTPUT_PRICE_PER_MILLION", "CHAT_STRONG_API_KEY",
		"CHAT_VOICE_MODEL_DIR", "CHAT_VOICE_CONCURRENCY", "ORT_LIB_PATH"} {
		if !strings.Contains(joined, ","+want+",") {
			t.Errorf("schema lacks %s", want)
		}
	}
	byName := map[string]string{}
	for _, f := range fields {
		byName[f.Name] = string(f.Type)
	}
	for _, secret := range []string{"CHAT_API_KEY", "CHAT_STRONG_API_KEY"} {
		if byName[secret] != string(plugin.ConfigSecret) {
			t.Errorf("%s type = %q, want secret", secret, byName[secret])
		}
	}
	// CHAT_VOICE_DOWNLOAD is a bool, default false, label "Download the
	// voice model".
	var voiceDownload *plugin.ConfigField
	for i, f := range fields {
		if f.Name == "CHAT_VOICE_DOWNLOAD" {
			voiceDownload = &fields[i]
		}
	}
	if voiceDownload == nil {
		t.Fatal("schema lacks CHAT_VOICE_DOWNLOAD")
	}
	if byName["CHAT_VOICE_DOWNLOAD"] != string(plugin.ConfigBool) {
		t.Errorf("CHAT_VOICE_DOWNLOAD type = %q, want bool", byName["CHAT_VOICE_DOWNLOAD"])
	}
	if voiceDownload.Label != "Download the voice model" {
		t.Errorf("CHAT_VOICE_DOWNLOAD label = %q", voiceDownload.Label)
	}
	if d, ok := voiceDownload.Default.(bool); !ok || d != false {
		t.Errorf("CHAT_VOICE_DOWNLOAD default = %#v, want false", voiceDownload.Default)
	}
	for _, price := range []string{"CHAT_CACHED_INPUT_PRICE_PER_MILLION", "CHAT_STRONG_INPUT_PRICE_PER_MILLION", "CHAT_STRONG_CACHED_INPUT_PRICE_PER_MILLION", "CHAT_STRONG_OUTPUT_PRICE_PER_MILLION"} {
		if byName[price] != string(plugin.ConfigFloat) {
			t.Errorf("%s type = %q, want float", price, byName[price])
		}
	}
	// The strong key renders right after the strong model.
	for i, n := range names {
		if n == "CHAT_STRONG_MODEL" && (i+1 >= len(names) || names[i+1] != "CHAT_STRONG_API_KEY") {
			t.Errorf("CHAT_STRONG_API_KEY does not follow CHAT_STRONG_MODEL: %v", names)
		}
	}
}

// TestLoadChatConfigFrom_StrongSeat pins the strong seat's all-or-nothing
// rule: both keys empty is no strong tier and no fault, one without the
// other is a fault naming the missing key, and both set is a configured
// seat with its own header, prices and key.
func TestLoadChatConfigFrom_StrongSeat(t *testing.T) {
	cfg, reason := loadChatConfigFrom(map[string]string{"CHAT_STRONG_ENDPOINT": "", "CHAT_STRONG_MODEL": ""}, map[string]string{})
	if reason != "" {
		t.Fatalf("both empty reason = %q, want none", reason)
	}
	if cfg.StrongConfigured() {
		t.Error("both empty configured a strong seat")
	}

	_, reason = loadChatConfigFrom(map[string]string{"CHAT_STRONG_ENDPOINT": "https://strong.example/v1"}, map[string]string{})
	if !strings.HasPrefix(reason, "CHAT_STRONG_MODEL is not set") {
		t.Errorf("endpoint only reason = %q, want it to name CHAT_STRONG_MODEL", reason)
	}
	_, reason = loadChatConfigFrom(map[string]string{"CHAT_STRONG_MODEL": "big-1"}, map[string]string{})
	if !strings.HasPrefix(reason, "CHAT_STRONG_ENDPOINT is not set") {
		t.Errorf("model only reason = %q, want it to name CHAT_STRONG_ENDPOINT", reason)
	}

	cfg, reason = loadChatConfigFrom(map[string]string{
		"CHAT_STRONG_ENDPOINT":                       "https://strong.example/v1",
		"CHAT_STRONG_MODEL":                          "big-1",
		"CHAT_STRONG_SESSION_HEADER":                 "x-strong-session",
		"CHAT_STRONG_INPUT_PRICE_PER_MILLION":        "3",
		"CHAT_STRONG_CACHED_INPUT_PRICE_PER_MILLION": "0.3",
		"CHAT_STRONG_OUTPUT_PRICE_PER_MILLION":       "15",
	}, map[string]string{"CHAT_STRONG_API_KEY": "sk"})
	if reason != "" {
		t.Fatalf("both set reason = %q", reason)
	}
	want := Seat{Endpoint: "https://strong.example/v1", Model: "big-1", SessionHeader: "x-strong-session",
		InputPricePerMillion: 3, CachedInputPricePerMillion: 0.3, OutputPricePerMillion: 15, APIKey: "sk", ReasoningEffort: "default"}
	if !cfg.StrongConfigured() || cfg.Strong != want {
		t.Errorf("strong = %+v, want %+v", cfg.Strong, want)
	}
	if cfg.Default.APIKey != "" {
		t.Errorf("default key = %q, want the strong key kept to its seat", cfg.Default.APIKey)
	}

	// The strong header defaults like the default seat's.
	cfg, _ = loadChatConfigFrom(map[string]string{"CHAT_STRONG_ENDPOINT": "https://s/v1", "CHAT_STRONG_MODEL": "m"}, map[string]string{})
	if cfg.Strong.SessionHeader != defaultSessionHeader {
		t.Errorf("strong header = %q, want %q", cfg.Strong.SessionHeader, defaultSessionHeader)
	}
}

// TestDeclareValues_NewKeysRoundTrip pins that every key this plan added
// travels ini (or secrets) → Config → declareValues under its own name,
// and that each names a schema field.
func TestDeclareValues_NewKeysRoundTrip(t *testing.T) {
	ini := map[string]string{
		"CHAT_CACHED_INPUT_PRICE_PER_MILLION":        "0.25",
		"CHAT_STRONG_ENDPOINT":                       "https://strong.example/v1",
		"CHAT_STRONG_MODEL":                          "big-1",
		"CHAT_STRONG_SESSION_HEADER":                 "x-strong-session",
		"CHAT_STRONG_INPUT_PRICE_PER_MILLION":        "3",
		"CHAT_STRONG_CACHED_INPUT_PRICE_PER_MILLION": "0.3",
		"CHAT_STRONG_OUTPUT_PRICE_PER_MILLION":       "15",
	}
	cfg, reason := loadChatConfigFrom(ini, map[string]string{"CHAT_STRONG_API_KEY": "sk"})
	if reason != "" {
		t.Fatalf("reason = %q", reason)
	}
	values := declareValues(cfg)
	want := map[string]any{
		"CHAT_CACHED_INPUT_PRICE_PER_MILLION":        0.25,
		"CHAT_STRONG_ENDPOINT":                       "https://strong.example/v1",
		"CHAT_STRONG_MODEL":                          "big-1",
		"CHAT_STRONG_SESSION_HEADER":                 "x-strong-session",
		"CHAT_STRONG_INPUT_PRICE_PER_MILLION":        3.0,
		"CHAT_STRONG_CACHED_INPUT_PRICE_PER_MILLION": 0.3,
		"CHAT_STRONG_OUTPUT_PRICE_PER_MILLION":       15.0,
		"CHAT_STRONG_API_KEY":                        "sk",
	}
	fields, err := configSchema()
	if err != nil {
		t.Fatalf("configSchema: %v", err)
	}
	known := map[string]bool{}
	for _, f := range fields {
		known[f.Name] = true
	}
	for key, v := range want {
		if values[key] != v {
			t.Errorf("declareValues[%s] = %v, want %v", key, values[key], v)
		}
		if !known[key] {
			t.Errorf("%s is not a schema field", key)
		}
	}
}

// TestShippedIni_NoStrongSeat pins that the shipped ini ships no strong
// tier: no model id, endpoint or price for it is hard-coded.
func TestShippedIni_NoStrongSeat(t *testing.T) {
	values := plugin.ReadConfigMerged("../../configs/chat-plugin.ini")
	if len(values) == 0 {
		t.Fatal("shipped ini not read")
	}
	cfg, reason := loadChatConfigFrom(values, map[string]string{})
	if reason != "" {
		t.Fatalf("shipped ini reason = %q", reason)
	}
	if cfg.StrongConfigured() || cfg.Strong.Endpoint != "" || cfg.Strong.Model != "" {
		t.Errorf("shipped strong seat = %+v, want empty", cfg.Strong)
	}
	if cfg.Strong.InputPricePerMillion != 0 || cfg.Strong.CachedInputPricePerMillion != 0 || cfg.Strong.OutputPricePerMillion != 0 {
		t.Errorf("shipped strong prices = %+v, want zero", cfg.Strong)
	}
}

// TestLoadChatConfigFrom_ReasoningEffort pins the per-seat reasoning
// effort: absent reads as default, each of the five values is accepted for
// each seat, and anything else is a fault naming the key.
func TestLoadChatConfigFrom_ReasoningEffort(t *testing.T) {
	cfg, reason := loadChatConfigFrom(map[string]string{}, nil)
	if reason != "" {
		t.Fatalf("reason = %q", reason)
	}
	if cfg.Default.ReasoningEffort != "default" || cfg.Strong.ReasoningEffort != "default" {
		t.Errorf("absent = %q/%q, want default/default", cfg.Default.ReasoningEffort, cfg.Strong.ReasoningEffort)
	}
	for _, v := range []string{"default", "none", "low", "medium", "high"} {
		cfg, reason := loadChatConfigFrom(map[string]string{
			"CHAT_REASONING_EFFORT":        v,
			"CHAT_STRONG_REASONING_EFFORT": v,
		}, nil)
		if reason != "" {
			t.Fatalf("%s: reason = %q", v, reason)
		}
		if cfg.Default.ReasoningEffort != v || cfg.Strong.ReasoningEffort != v {
			t.Errorf("%s: got %q/%q", v, cfg.Default.ReasoningEffort, cfg.Strong.ReasoningEffort)
		}
		values := declareValues(cfg)
		if values["CHAT_REASONING_EFFORT"] != v || values["CHAT_STRONG_REASONING_EFFORT"] != v {
			t.Errorf("%s: declareValues = %v/%v", v, values["CHAT_REASONING_EFFORT"], values["CHAT_STRONG_REASONING_EFFORT"])
		}
	}
	for _, key := range []string{"CHAT_REASONING_EFFORT", "CHAT_STRONG_REASONING_EFFORT"} {
		_, reason := loadChatConfigFrom(map[string]string{key: "extreme"}, nil)
		if !strings.Contains(reason, key) || !strings.Contains(reason, "default, none, low, medium, high") {
			t.Errorf("%s: reason = %q, want the key and the five values", key, reason)
		}
	}
}

// TestShippedIni_ReasoningEffortIsAnEnum pins the shipped keys: both ship
// as default and the schema declares them as enums of the five values.
func TestShippedIni_ReasoningEffortIsAnEnum(t *testing.T) {
	values := plugin.ReadConfigMerged("../../configs/chat-plugin.ini")
	fields, err := configSchema()
	if err != nil {
		t.Fatalf("configSchema: %v", err)
	}
	for _, key := range []string{"CHAT_REASONING_EFFORT", "CHAT_STRONG_REASONING_EFFORT"} {
		if values[key] != "default" {
			t.Errorf("%s ships %q, want default", key, values[key])
		}
		found := false
		for _, f := range fields {
			if f.Name == key {
				found = true
				if len(f.Options) != 5 {
					t.Errorf("%s options = %v, want five", key, f.Options)
				}
			}
		}
		if !found {
			t.Errorf("%s not in the schema", key)
		}
	}
}

// TestLoadChatConfigFrom_VisionModels pins the vision list: absent is
// empty, entries are trimmed with empties dropped, TakesImages matches a
// listed model only, and the value round-trips through declareValues.
func TestLoadChatConfigFrom_VisionModels(t *testing.T) {
	cfg, reason := loadChatConfigFrom(map[string]string{}, nil)
	if reason != "" {
		t.Fatalf("reason = %q", reason)
	}
	if len(cfg.VisionModels) != 0 || cfg.TakesImages("m") {
		t.Errorf("absent = %+v, want empty", cfg.VisionModels)
	}
	cfg, reason = loadChatConfigFrom(map[string]string{"CHAT_VISION_MODELS": " a , ,b "}, nil)
	if reason != "" {
		t.Fatalf("reason = %q", reason)
	}
	if len(cfg.VisionModels) != 2 || cfg.VisionModels[0] != "a" || cfg.VisionModels[1] != "b" {
		t.Errorf("vision = %+v, want [a b]", cfg.VisionModels)
	}
	if !cfg.TakesImages("a") || cfg.TakesImages("c") {
		t.Errorf("takes a/c = %v/%v, want true/false", cfg.TakesImages("a"), cfg.TakesImages("c"))
	}
	if got := declareValues(cfg)["CHAT_VISION_MODELS"]; got != "a,b" {
		t.Errorf("declareValues = %v, want a,b", got)
	}
}
