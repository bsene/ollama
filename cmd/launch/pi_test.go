package launch

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestPiIntegration(t *testing.T) {
	pi := &Pi{}

	t.Run("String", func(t *testing.T) {
		if got := pi.String(); got != "Pi" {
			t.Errorf("String() = %q, want %q", got, "Pi")
		}
	})

	t.Run("implements Runner", func(t *testing.T) {
		var _ Runner = pi
	})
}

func TestPiInstallSpec_UsesOfficialPackage(t *testing.T) {
	spec, err := LookupIntegrationSpec("pi")
	if err != nil {
		t.Fatalf("LookupIntegrationSpec(pi) error = %v", err)
	}

	want := []string{"npm", "install", "-g", piNpmPackage + "@latest"}
	if got := spec.Install.Command; !slices.Equal(got, want) {
		t.Fatalf("pi install command = %v, want %v", got, want)
	}
}

func TestPiSetupOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell")
	}
	stderr := captureStderr(t, func() {
		cmd := exec.Command("sh", "-c", "echo cloning >&2; echo progress; printf 'ollama-pi-ready\\r\\n'")
		if err := runPiSetupCommand(cmd, "ollama-pi-ready"); err != nil {
			t.Fatal(err)
		}
	})
	if stderr != "" {
		t.Fatalf("successful setup printed %q", stderr)
	}
	cmd := exec.Command("sh", "-c", "echo 'could not access plugin repository' >&2; exit 1")
	if err := runPiSetupCommand(cmd, "ollama-pi-ready"); err == nil || !strings.Contains(err.Error(), "could not access plugin repository") {
		t.Fatalf("missing installer diagnostic: %v", err)
	}
	cmd = exec.Command("sh", "-c", "echo help; echo 'extension failed to load' >&2")
	if err := runPiSetupCommand(cmd, "ollama-pi-ready"); err == nil || !strings.Contains(err.Error(), "extension failed to load") {
		t.Fatalf("missing setup diagnostic: %v", err)
	}
}

func TestPiRun_InstallLifecycle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell test binaries")
	}

	const piScript = `#!/bin/sh
echo "$1" >> "$HOME/pi.log"
if [ "$1" = "--version" ]; then echo 1.5.2; exit 0; fi
if [ "$1" = "--no-extensions" ]; then echo ollama-pi-ready; fi
`
	withConfirm := func(t *testing.T, accept bool) {
		t.Helper()
		oldConfirm := DefaultConfirmPrompt
		DefaultConfirmPrompt = func(string, ConfirmOptions) (bool, error) { return accept, nil }
		t.Cleanup(func() { DefaultConfirmPrompt = oldConfirm })
	}

	t.Run("Pi missing without npm or Git", func(t *testing.T) {
		root := t.TempDir()
		setTestHome(t, root)
		t.Setenv("PATH", root)
		const want = "Pi is not installed and npm was not found on PATH.\nInstall Node.js LTS (includes npm) from https://nodejs.org/, then rerun `ollama launch pi`."
		if err := (&Pi{}).Run("", nil, nil); err == nil || err.Error() != want {
			t.Fatalf("expected Node.js installation guidance, got %v", err)
		}
	})

	t.Run("Pi missing and user accepts install", func(t *testing.T) {
		root := t.TempDir()
		setTestHome(t, root)
		t.Setenv("PATH", root)
		linkScript(t, filepath.Join(root, "npm"), `#!/bin/sh
echo "$@" >> "$HOME/npm.log"
/bin/cat > "$HOME/pi" <<'EOS'
`+piScript+`EOS
/bin/chmod +x "$HOME/pi"
`)
		withConfirm(t, true)
		if err := (&Pi{}).Run("", nil, []string{"--continue"}); err != nil {
			t.Fatal(err)
		}
		npmCalls, err := os.ReadFile(filepath.Join(root, "npm.log"))
		if err != nil || string(npmCalls) != "install -g "+piNpmPackage+"@latest\n" {
			t.Fatalf("unexpected npm calls: %s (%v)", npmCalls, err)
		}
		piCalls, err := os.ReadFile(filepath.Join(root, "pi.log"))
		if err != nil || string(piCalls) != "--version\n--no-extensions\n--continue\n" {
			t.Fatalf("unexpected Pi calls: %s (%v)", piCalls, err)
		}
	})

	t.Run("Pi missing and user declines install", func(t *testing.T) {
		root := t.TempDir()
		setTestHome(t, root)
		t.Setenv("PATH", root)
		linkScript(t, filepath.Join(root, "npm"), "#!/bin/sh\nexit 1\n")
		withConfirm(t, false)
		err := (&Pi{}).Run("", nil, nil)
		if err == nil || !strings.Contains(err.Error(), "pi installation cancelled") {
			t.Fatalf("expected cancellation, got %v", err)
		}
	})

	for _, npmAvailable := range []bool{false, true} {
		t.Run(fmt.Sprintf("installed Pi is reused with npm available=%t", npmAvailable), func(t *testing.T) {
			root := t.TempDir()
			setTestHome(t, root)
			t.Setenv("PATH", root)
			linkScript(t, filepath.Join(root, "pi"), piScript)
			if npmAvailable {
				linkScript(t, filepath.Join(root, "npm"), fmt.Sprintf("#!/bin/sh\necho called >> %q\nexit 1\n", filepath.Join(root, "npm.log")))
			}
			if err := (&Pi{}).Run("", nil, []string{"--continue"}); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(root, "npm.log")); !os.IsNotExist(err) {
				t.Fatalf("installed Pi should not require npm: %v", err)
			}
			calls, err := os.ReadFile(filepath.Join(root, "pi.log"))
			if err != nil || string(calls) != "--version\n--no-extensions\n--continue\n" {
				t.Fatalf("unexpected Pi calls: %s (%v)", calls, err)
			}
		})
	}
}

func TestPiRequiresSupportedVersionBeforePluginSetup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX fake Pi executable")
	}
	for _, tc := range []struct {
		version string
		accept  bool
	}{
		{"0.67.0", false},
		{"1.5.1", false},
		{"1.5.2-rc.1", false},
		{"1.5.2", true},
		{"v1.5.2", true},
		{"1.5.10", true},
		{"unknown", false},
	} {
		t.Run(tc.version, func(t *testing.T) {
			root := t.TempDir()
			setTestHome(t, root)
			t.Setenv("PATH", root)
			log := filepath.Join(root, "pi.log")
			bin := filepath.Join(root, "pi")
			script := fmt.Sprintf("#!/bin/sh\necho \"$@\" >> %q\nif [ \"$1\" = \"--version\" ]; then echo %q; exit 0; fi\nexit 1\n", log, tc.version)
			linkScript(t, bin, script)
			if tc.accept {
				if err := checkPiVersion(bin); err != nil {
					t.Fatal(err)
				}
				return
			}
			_, err := preparePi(IntegrationLaunchRequest{})
			if err == nil || !strings.Contains(err.Error(), "Pi 1.5.2 or newer") || !strings.Contains(err.Error(), "npm install -g "+piNpmPackage+"@latest") {
				t.Fatalf("expected a manual-upgrade message, got %v", err)
			}
			calls, err := os.ReadFile(log)
			if err != nil || string(calls) != "--version\n" {
				t.Fatalf("incompatible Pi must stop before package setup: %s (%v)", calls, err)
			}
		})
	}
}

func TestPiLaunchMissingModel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX fake Pi executable")
	}
	const model = "missing:1b"
	launched := "--provider ollama --model ollama/" + model
	for _, tc := range []struct {
		name        string
		model       string
		args        []string
		installed   bool
		interactive bool
		yes         bool
		decline     bool
		pullError   bool
		unreachable bool
		wantPrompt  bool
		wantPull    bool
		wantLaunch  string
		wantErr     string
	}{
		{name: "installed model starts without a question", model: model, installed: true, interactive: true, wantLaunch: launched},
		{name: "accepted download starts Pi", model: model, interactive: true, wantPrompt: true, wantPull: true, wantLaunch: launched},
		{name: "qualified name is downloaded without its provider", model: "ollama/" + model, interactive: true, wantPrompt: true, wantPull: true, wantLaunch: launched},
		{name: "declined download does not start Pi", model: model, interactive: true, decline: true, wantPrompt: true, wantErr: "cancelled"},
		{name: "yes downloads without a question", model: model, yes: true, wantPull: true, wantLaunch: launched},
		{name: "headless launch explains how to download", model: model, wantErr: "run 'ollama pull missing:1b' first, or use --yes"},
		{name: "failed download does not start Pi", model: model, yes: true, pullError: true, wantPull: true, wantErr: "failed to pull missing:1b"},
		{name: "offline never downloads", model: model, args: []string{"--offline"}, yes: true, wantErr: "cannot be downloaded offline"},
		{name: "unreachable server is left to Pi", model: model, yes: true, unreachable: true, wantLaunch: launched},
		{name: "server Cloud model is never downloaded", model: "fixture:cloud", yes: true, wantLaunch: "--provider ollama --model ollama/fixture:cloud"},
		{name: "direct Cloud model is never downloaded", model: "cloud/fixture", yes: true, wantLaunch: "--provider ollama --model ollama/cloud/fixture"},
		{name: "model in Pi arguments goes directly to Pi", model: model, args: []string{"--model", "other"}, yes: true, wantLaunch: "--model other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			setTestHome(t, root)
			t.Setenv("PATH", root)
			t.Setenv("PI_OFFLINE", "")
			log := filepath.Join(root, "launched.log")
			linkScript(t, filepath.Join(root, "pi"), fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--version" ]; then echo 1.5.2; exit 0; fi
if [ "$1" = "--no-extensions" ]; then echo ollama-pi-ready; exit 0; fi
echo "$@" >> %q
`, log))

			var pulled []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct{ Model, Name string }
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Errorf("%s: %v", r.URL.Path, err)
				}
				switch r.URL.Path {
				case "/api/show":
					if req.Model != model {
						t.Errorf("unexpected model lookup: %q", req.Model)
					}
					if !tc.installed {
						http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
						return
					}
					fmt.Fprint(w, `{}`)
				case "/api/pull":
					pulled = append(pulled, cmp.Or(req.Model, req.Name))
					if tc.pullError {
						fmt.Fprintln(w, `{"error":"file does not exist"}`)
						return
					}
					fmt.Fprintln(w, `{"status":"success"}`)
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
				}
			}))
			defer server.Close()
			t.Setenv("OLLAMA_HOST", server.URL)
			if tc.unreachable {
				server.Close()
			}

			oldInteractive, oldConfirm := isInteractiveSession, DefaultConfirmPrompt
			t.Cleanup(func() { isInteractiveSession, DefaultConfirmPrompt = oldInteractive, oldConfirm })
			isInteractiveSession = func() bool { return tc.interactive }
			var prompts []string
			DefaultConfirmPrompt = func(prompt string, _ ConfirmOptions) (bool, error) {
				prompts = append(prompts, prompt)
				return !tc.decline, nil
			}

			policy := defaultLaunchPolicy(tc.interactive, tc.yes)
			err := LaunchIntegration(t.Context(), IntegrationLaunchRequest{Name: "pi", ModelOverride: tc.model, ExtraArgs: tc.args, Policy: &policy})
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("launch error = %v, want %q", err, tc.wantErr)
			}
			if tc.wantPrompt != slices.Equal(prompts, []string{"Download " + model + "?"}) || !tc.wantPrompt && len(prompts) != 0 {
				t.Fatalf("unexpected prompts: %q", prompts)
			}
			if tc.wantPull != slices.Equal(pulled, []string{model}) || !tc.wantPull && len(pulled) != 0 {
				t.Fatalf("unexpected downloads: %q", pulled)
			}
			got, err := os.ReadFile(log)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if strings.TrimSpace(string(got)) != tc.wantLaunch {
				t.Fatalf("Pi launch = %q, want %q", got, tc.wantLaunch)
			}
		})
	}
}
