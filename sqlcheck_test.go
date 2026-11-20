package sqlcheck

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAnalyzerMetadata(t *testing.T) {
	if Analyzer == nil {
		t.Fatal("Analyzer is nil")
	}
	if Analyzer.Name != "sqlcheck" {
		t.Errorf("expected Analyzer.Name to be 'sqlcheck', got %q", Analyzer.Name)
	}
	if Analyzer.Doc == "" {
		t.Error("expected Analyzer.Doc to not be empty")
	}
	if Analyzer.Run == nil {
		t.Error("expected Analyzer.Run to not be nil")
	}
	if Analyser != Analyzer {
		t.Error("expected Analyser alias to match Analyzer")
	}
}

func TestFindEnvFile(t *testing.T) {
	tmp := t.TempDir()
	subDir := filepath.Join(tmp, "pkg", "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("failed to create test directory: %v", err)
	}

	// Should return false when no .env exists
	if _, ok := findEnvFile(subDir); ok {
		t.Errorf("expected findEnvFile to return false when no .env exists")
	}

	// Create .env in root tmp
	envPath := filepath.Join(tmp, ".env")
	if err := os.WriteFile(envPath, []byte("DATABASE_URL=postgres://localhost/test"), 0o600); err != nil {
		t.Fatalf("failed to write .env file: %v", err)
	}

	foundPath, ok := findEnvFile(subDir)
	if !ok {
		t.Errorf("expected findEnvFile to find .env in parent directory")
	}
	if foundPath != envPath {
		t.Errorf("expected path %q, got %q", envPath, foundPath)
	}

	// If go.mod is present in subDir, search stops there
	goModPath := filepath.Join(subDir, "go.mod")
	if err := os.WriteFile(goModPath, []byte("module testpkg\n"), 0o600); err != nil {
		t.Fatalf("failed to write dummy go.mod: %v", err)
	}

	if _, ok := findEnvFile(subDir); ok {
		t.Errorf("expected findEnvFile to stop traversing at go.mod boundary")
	}
}
