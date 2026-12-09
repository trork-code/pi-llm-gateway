package config

import (
	"os"
	"path/filepath"
	"testing"
)

func writeTemp(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "models.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const validYAML = `
default_model: pi-default

models:
  pi-default:
    provider: anthropic
    model: claude-sonnet-4-6
  pi-fast:
    provider: openai
    model: gpt-4.1-mini

providers:
  openai:
    base_url: https://api.openai.com/v1
  anthropic:
    base_url: https://api.anthropic.com/v1
`

func TestLoad_OK(t *testing.T) {
	cfg, err := Load(writeTemp(t, validYAML))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	mc, ok := cfg.Resolve("pi-fast")
	if !ok || mc.Provider != "openai" || mc.Model != "gpt-4.1-mini" {
		t.Fatalf("Resolve(pi-fast) = %+v, ok = %v", mc, ok)
	}
	if cfg.Models["pi-default"].Model != "claude-sonnet-4-6" {
		t.Fatalf("pi-default = %+v", cfg.Models["pi-default"])
	}
}

func TestLoad_UnknownProvider(t *testing.T) {
	bad := `
default_model: a
models:
  a:
    provider: missing
    model: x
providers: {}
`
	if _, err := Load(writeTemp(t, bad)); err == nil {
		t.Fatal("存在しないprovider参照が弾かれていません")
	}
}

func TestLoad_DefaultModelMissing(t *testing.T) {
	bad := `
default_model: nope
models:
  a:
    provider: openai
    model: x
providers:
  openai:
    base_url: https://api.openai.com/v1
`
	if _, err := Load(writeTemp(t, bad)); err == nil {
		t.Fatal("存在しないdefault_modelが弾かれていません")
	}
}

// --- ResolveRequest(実モデル名キーの新規約) -----------------------------------

const mixedYAML = `
default_model: minimax-m3.1-flash
models:
  minimax-m3.1-flash:
    provider: minimax
  pi-glm:
    provider: ollamacloud
    model: glm-5.3-flash:cloud
  glm-5.3-flash:cloud:
    provider: ollamacloud
providers:
  minimax:
    base_url: https://api.minimax.io/v1
  ollamacloud:
    base_url: https://ollama.com/v1
`

// 実モデル名キーで解決できる(pi id = 実モデル名)。legacyエイリアスも先に完全一致で受理。
func TestResolveRequest(t *testing.T) {
	cfg, err := Load(writeTemp(t, mixedYAML))
	if err != nil {
		t.Fatal(err)
	}
	if mc, ok := cfg.ResolveRequest("minimax-m3.1-flash"); !ok || mc.Provider != "minimax" {
		t.Errorf("model-name key = %+v, %v", mc, ok)
	}
	if mc, ok := cfg.ResolveRequest("glm-5.3-flash:cloud"); !ok || mc.Provider != "ollamacloud" {
		t.Errorf("model-name key(legacyと同一名) = %+v, %v", mc, ok)
	}
	// legacy: エイリアスキー完全一致が優先(既存セッションの互換)
	if mc, ok := cfg.ResolveRequest("pi-glm"); !ok || mc.Model != "glm-5.3-flash:cloud" {
		t.Errorf("legacy alias = %+v, %v", mc, ok)
	}
	if _, ok := cfg.ResolveRequest("nope"); ok {
		t.Error("unknown id must not resolve")
	}
}

func TestModelNameSetAndLegacy(t *testing.T) {
	cfg, err := Load(writeTemp(t, mixedYAML))
	if err != nil {
		t.Fatal(err)
	}
	names := cfg.ModelNameSet()
	if len(names) != 2 || names[0] != "glm-5.3-flash:cloud" || names[1] != "minimax-m3.1-flash" {
		t.Errorf("ModelNameSet = %v", names)
	}
	if legacy := cfg.LegacyAliases(); len(legacy) != 1 || legacy[0] != "pi-glm" {
		t.Errorf("LegacyAliases = %v", legacy)
	}
	if owners := cfg.FindOwnersOfModel("glm-5.3-flash:cloud"); len(owners) != 2 || owners[0] != "glm-5.3-flash:cloud" || owners[1] != "pi-glm" {
		t.Errorf("FindOwnersOfModel = %v", owners)
	}
}

// --- LoadAllowEmpty(ウィザード --skip-model 環境の空許容) ---------------------

// 空(models 0件・default_model無し)は許される。
const emptyYAML = `
models: {}
providers:
  openai:
    base_url: https://api.openai.com/v1
`

func TestLoadAllowEmpty_EmptyOK(t *testing.T) {
	if _, err := LoadAllowEmpty(writeTemp(t, emptyYAML)); err != nil {
		t.Fatalf("空configは許容されるべき: %v", err)
	}
}

// M6 回帰: default_model が空でも、モデルが登録されている場合は Validate と同一の
// 検査(未知provider参照・必須項目)を行うこと。"空許容"は models 0件のときだけ。
func TestLoadAllowEmpty_ModelsPresentStillValidated(t *testing.T) {
	broken := `
default_model: ""
models:
  broken:
    provider: nosuch
    model: x
providers:
  real:
    base_url: https://api.openai.com/v1
`
	if _, err := LoadAllowEmpty(writeTemp(t, broken)); err == nil {
		t.Fatal("default_modelが空でも未知providerの参照は弾かれるべき(M6回帰)")
	}
	badBase := `
default_model: ""
models:
  m:
    provider: real
    model: x
providers:
  real:
    base_url: ""
`
	if _, err := LoadAllowEmpty(writeTemp(t, badBase)); err == nil {
		t.Fatal("base_url欠落のprovider参照は弾かれるべき")
	}
}
