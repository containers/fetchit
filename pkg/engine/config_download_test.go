package engine

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"
)

func configDownloadPaths(t *testing.T) {
	t.Helper()
	oldPath, oldBackup, oldLogger := defaultConfigPath, defaultConfigBackup, logger
	directory := t.TempDir()
	defaultConfigPath = filepath.Join(directory, "config.yaml")
	defaultConfigBackup = filepath.Join(directory, "config-backup.yaml")
	logger = zap.NewNop().Sugar()
	t.Cleanup(func() { defaultConfigPath, defaultConfigBackup, logger = oldPath, oldBackup, oldLogger })
}

func TestConfigDownloadPreservesFilesOnInvalidResponse(t *testing.T) {
	configDownloadPaths(t)
	const original = "targetConfigs: []\n"
	const backup = "images: []\n"
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"server error", "500: Internal Server Error", 500},
		{"not found", "targetConfigs: []", 404},
		{"no content", "", 204},
		{"empty", "", 200},
		{"HTML", "<html>error</html>", 200},
		{"YAML syntax", "targetConfigs: [", 200},
		{"error mapping", "500: Internal Server Error", 200},
		{"wrong shape", "targetConfigs: invalid", 200},
		{"unknown field", "targetConfigz: []", 200},
		{"multiple documents", "targetConfigs: []\n---\nimages: []", 200},
		{"oversized", strings.Repeat("x", (1<<20)+1), 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(defaultConfigPath, []byte(original), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(defaultConfigBackup, []byte(backup), 0600); err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			for _, initial := range []bool{false, true} {
				updated, err := downloadUpdateConfigFile(server.URL, true, initial, "", "", "")
				if updated || err == nil {
					t.Fatalf("invalid response accepted: updated=%v err=%v", updated, err)
				}
				for path, want := range map[string]string{defaultConfigPath: original, defaultConfigBackup: backup} {
					got, err := os.ReadFile(path)
					if err != nil || string(got) != want {
						t.Fatalf("%s changed: %q %v", path, got, err)
					}
				}
			}
		})
	}
}

func TestConfigDownloadUpdateAndBackup(t *testing.T) {
	configDownloadPaths(t)
	original := "targetConfigs: []\n"
	desired := "configReload:\n  configURL: https://example.com/config.yaml\n  schedule: '*/1 * * * *'\ntargetConfigs: []\n"
	if err := os.WriteFile(defaultConfigPath, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer temporary-token" {
			t.Errorf("unexpected authorization header: %q", got)
		}
		_, _ = w.Write([]byte(desired))
	}))
	defer server.Close()
	updated, err := downloadUpdateConfigFile(server.URL, true, false, "temporary-token", "", "")
	if err != nil || !updated {
		t.Fatalf("update failed: %v", err)
	}
	for path, want := range map[string]string{defaultConfigPath: desired, defaultConfigBackup: original} {
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Fatalf("%s: %q %v", path, got, err)
		}
		info, _ := os.Stat(path)
		if info.Mode().Perm() != 0600 {
			t.Fatal("config permissions changed")
		}
	}
	updated, err = downloadUpdateConfigFile(server.URL, true, false, "temporary-token", "", "")
	if err != nil || updated {
		t.Fatalf("unchanged response: %v %v", updated, err)
	}
	entries, _ := filepath.Glob(filepath.Join(filepath.Dir(defaultConfigPath), ".fetchit-config-*"))
	if len(entries) != 0 {
		t.Fatal("staged files leaked")
	}
}

func TestConfigDownloadAuthHeaders(t *testing.T) {
	configDownloadPaths(t)
	for _, tc := range []struct {
		name                    string
		pat, username, password string
		wantAuthorization       string
		wantErr                 bool
	}{
		{name: "no credentials"},
		{name: "pat uses bearer", pat: "temporary-token", wantAuthorization: "Bearer temporary-token"},
		{name: "basic auth", username: "user", password: "pass", wantAuthorization: "Basic dXNlcjpwYXNz"},
		{name: "basic auth overrides pat", pat: "temporary-token", username: "user", password: "pass", wantAuthorization: "Basic dXNlcjpwYXNz"},
		{name: "pat with control characters", pat: "temporary-token\r\nX-Injected: 1", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Buffered so the handler never blocks, and the test goroutine reads
			// the value the handler sent instead of sharing a variable.
			headers := make(chan string, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				headers <- r.Header.Get("Authorization")
				_, _ = w.Write([]byte("targetConfigs: []\n"))
			}))
			defer server.Close()
			updated, err := downloadUpdateConfigFile(server.URL, false, true, tc.pat, tc.username, tc.password)
			if tc.wantErr {
				if err == nil || updated {
					t.Fatalf("invalid token accepted: updated=%v err=%v", updated, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("download failed: %v", err)
			}
			if got := <-headers; got != tc.wantAuthorization {
				t.Fatalf("authorization header = %q, want %q", got, tc.wantAuthorization)
			}
		})
	}
}

func TestConfigDownloadInitialAndWriteFailure(t *testing.T) {
	configDownloadPaths(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("targetConfigs: []\n")) }))
	defer server.Close()
	updated, err := downloadUpdateConfigFile(server.URL, false, true, "", "", "")
	if err != nil || !updated {
		t.Fatalf("initial download: %v %v", updated, err)
	}
	if _, err := os.Stat(defaultConfigBackup); !os.IsNotExist(err) {
		t.Fatal("initial download created backup")
	}
	if err := os.Remove(defaultConfigPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(defaultConfigPath, 0700); err != nil {
		t.Fatal(err)
	}
	updated, err = downloadUpdateConfigFile(server.URL, false, true, "", "", "")
	if updated || err == nil {
		t.Fatal("rename failure accepted")
	}
	info, err := os.Stat(defaultConfigPath)
	if err != nil || !info.IsDir() {
		t.Fatal("destination replaced on failure")
	}
}

func TestConfigReplacementPreservesBackupOnRenameFailure(t *testing.T) {
	for _, failure := range []string{"config", "backup"} {
		t.Run(failure, func(t *testing.T) {
			directory := t.TempDir()
			config := filepath.Join(directory, "config.yaml")
			backup := filepath.Join(directory, "backup.yaml")
			if err := os.WriteFile(config, []byte("old config"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(backup, []byte("older backup"), 0600); err != nil {
				t.Fatal(err)
			}
			calls := 0
			rename := func(from, to string) error {
				calls++
				if failure == "config" && calls == 1 || failure == "backup" && calls == 2 {
					return os.ErrPermission
				}
				return os.Rename(from, to)
			}
			updated, err := replaceConfigFiles(config, backup, []byte("new config"), []byte("old config"), true, rename)
			if updated || !errors.Is(err, os.ErrPermission) {
				t.Fatalf("failure classification: %v %v", updated, err)
			}
			for path, want := range map[string]string{config: "old config", backup: "older backup"} {
				got, err := os.ReadFile(path)
				if err != nil || string(got) != want {
					t.Fatalf("%s changed: %q %v", path, got, err)
				}
			}
			stages, _ := filepath.Glob(filepath.Join(directory, ".fetchit-config-*"))
			if len(stages) != 0 {
				t.Fatal("staging files leaked")
			}
		})
	}
}

func TestDisconnectedConfigValidationAndBackup(t *testing.T) {
	configDownloadPaths(t)
	original := "targetConfigs: []\n"
	source := filepath.Join(t.TempDir(), "device.yaml")
	if err := os.WriteFile(defaultConfigPath, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{"500: error", "targetConfigs: [", strings.Repeat("x", (1<<20)+1)} {
		if err := os.WriteFile(source, []byte(invalid), 0600); err != nil {
			t.Fatal(err)
		}
		updated, err := updateDisconnectedConfig(source, true, false)
		if err == nil || updated {
			t.Fatal("invalid device config accepted")
		}
		data, err := os.ReadFile(defaultConfigPath)
		if err != nil || string(data) != original {
			t.Fatal("invalid device config replaced active config")
		}
	}
	desired := "images: []\n"
	if err := os.WriteFile(source, []byte(desired), 0600); err != nil {
		t.Fatal(err)
	}
	updated, err := updateDisconnectedConfig(source, true, false)
	if err != nil || !updated {
		t.Fatalf("device config update failed: %v", err)
	}
	for path, want := range map[string]string{defaultConfigPath: desired, defaultConfigBackup: original} {
		data, err := os.ReadFile(path)
		if err != nil || string(data) != want {
			t.Fatalf("wrong configuration at %s: %q %v", path, data, err)
		}
	}
	if updated, err := updateDisconnectedConfig(source, true, false); updated || err != nil {
		t.Fatalf("unchanged device config updated: %v", err)
	}
}
