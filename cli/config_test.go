package cli

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katbyte/pandorest/client"
	"github.com/spf13/cobra"
)

const (
	testServer  = "https://nas:13378"
	testKey     = "a-key"
	testTool    = "item_get"
	testSet     = "curation"
	denyDeletes = "*_delete"
	// coreSet is the set a binary told nothing serves, listTool a read tool in it, scanTool a write tool outside it, and deleteTool a tool behind the
	// delete gate
	coreSet    = "core"
	listTool   = "library_list"
	scanTool   = "library_scan"
	deleteTool = "item_delete"
	tagOff     = "off"
)

// on is how a boolean is switched on from the environment or a file.
const on = "true"

// load reads a command line as the binary does and fills the rest of the settings from the environment given and the settings file in home.
// Reading the settings is go-kt's and tested there; what is tested here is that every setting of this tool is read that way.
func load(t *testing.T, home string, env map[string]string, args ...string) (*FlagData, error) {
	t.Helper()

	root := &cobra.Command{Use: toolName}
	f := configureFlags(root)
	f.from.Home = home
	f.from.Getenv = func(name string) (string, bool) {
		value, set := env[name]

		return value, set
	}
	if err := root.ParseFlags(args); err != nil {
		t.Fatalf("ParseFlags: %v", err)
	}
	err := f.load(root)

	return f, err
}

func write(t *testing.T, dir, name, body string) string {
	t.Helper()

	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

// A flag beats the environment, and the environment the settings file, so a container can override what is baked into an image.
func TestSettingsComeFromFlagsTheEnvironmentAndTheHomeFile(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	write(t, home, ".abs-mcp", "SERVER=http://from-home\nTOKEN=from-home\nENABLE_WRITE=true\nABS_ENABLE_DELETE=true\nDENY_TOOLS="+denyDeletes+"\nPROVIDER_TAG="+tagOff+"\nLISTEN=:1\n")

	f, err := load(t, home, map[string]string{"ABS_SERVER": "http://from-env", "ABS_PROVIDER_TAG": "zz-store:"}, "--provider-tag", "zz-typed:")
	if err != nil {
		t.Fatal(err)
	}
	if f.ProviderTag != "zz-typed:" || f.Server != "http://from-env" || f.Token != "from-home" {
		t.Errorf("tag %q, server %q, token from the file %t: want the flag, the environment, and the file for the rest", f.ProviderTag, f.Server, f.Token == "from-home")
	}
	if !f.Tools.EnableWrite || !f.Tools.EnableDelete || !slices.Equal(f.Tools.Deny, []string{denyDeletes}) || f.Serve.Listen != ":1" || f.Serve.Name != toolName || f.Serve.EnvPrefix != envPrefix {
		t.Errorf("the settings every server shares: %+v, %+v", f.Tools, f.Serve)
	}

	// with nothing anywhere, nothing is set but the tag's own default: the tool only reads, over stdio
	if f, err := load(t, t.TempDir(), nil); err != nil || f.Server != "" || f.Token != "" || f.ProviderTag != "zz-provider:" || f.Tools.EnableWrite || f.Serve.Listen != "" {
		t.Errorf("with nothing given = %+v, %v", f, err)
	}
}

// Every documented ABS_* variable has to reach its setting: one that does not is invisible until someone sets it and nothing happens.
func TestEveryEnvironmentVariableReachesItsSetting(t *testing.T) {
	t.Parallel()

	for _, env := range []struct {
		key, value string
		check      func(*FlagData) bool
	}{
		{"ABS_SERVER", testServer, func(f *FlagData) bool { return f.Server == testServer }},
		{"ABS_TOKEN", "tok", func(f *FlagData) bool { return f.Token == "tok" }},
		{"ABS_ALLOW_HTTP", on, func(f *FlagData) bool { return f.Plain.Allow }},
		{"ABS_ALLOW_HTTP_FOR", "nas:13378,nas:80", func(f *FlagData) bool { return slices.Equal(f.Plain.For, []string{"nas:13378", "nas:80"}) }},
		{"ABS_ENABLE_WRITE", on, func(f *FlagData) bool { return f.Tools.EnableWrite }},
		{"ABS_ENABLE_DELETE", on, func(f *FlagData) bool { return f.Tools.EnableDelete }},
		{"ABS_ASK", on, func(f *FlagData) bool { return f.Tools.Ask }},
		{"ABS_LISTEN", ":8080", func(f *FlagData) bool { return f.Serve.Listen == ":8080" }},
		{"ABS_AUTH_TOKEN", "bearer", func(f *FlagData) bool { return f.Serve.AuthToken == "bearer" }},
		{"ABS_ALLOW_NO_AUTH", on, func(f *FlagData) bool { return f.Serve.AllowNoAuth }},
		{"ABS_TOOLSETS", testSet, func(f *FlagData) bool { return slices.Equal(f.Tools.Toolsets, []string{testSet}) }},
		{"ABS_ALLOW_TOOLS", testTool, func(f *FlagData) bool { return slices.Equal(f.Tools.Allow, []string{testTool}) }},
		{"ABS_DENY_TOOLS", denyDeletes, func(f *FlagData) bool { return slices.Equal(f.Tools.Deny, []string{denyDeletes}) }},
		{"ABS_PROVIDERS", "audible.ca,audible", func(f *FlagData) bool { return slices.Equal(f.Providers, []string{"audible.ca", "audible"}) }},
		{"ABS_PROVIDER_TAG", tagOff, func(f *FlagData) bool { return f.ProviderTag == tagOff }},
		{"ABS_AUDIT_SKIP", "path-series", func(f *FlagData) bool { return slices.Equal(f.AuditSkip, []string{"path-series"}) }},
	} {
		if f, err := load(t, t.TempDir(), map[string]string{env.key: env.value}); err != nil || !env.check(f) {
			t.Errorf("%s=%s did not reach its setting: %v", env.key, env.value, err)
		}
	}
}

// --config names a settings file to read in place of the one in home, and a name in either that is no setting stops the start. --read-only was a
// setting once: a file that still holds it is told so, and not quietly left to do nothing.
func TestTheSettingsFile(t *testing.T) {
	t.Parallel()

	home, elsewhere := t.TempDir(), t.TempDir()
	write(t, home, ".abs-mcp", "SERVER=http://from-home\nTOKEN=from-home\n")
	named := write(t, elsewhere, "work", "SERVER=http://from-named\n")

	for name, how := range map[string]struct {
		env  map[string]string
		args []string
	}{
		"the flag":     {nil, []string{"--config", named}},
		"the variable": {map[string]string{"ABS_CONFIG": named}, nil},
	} {
		if f, err := load(t, home, how.env, how.args...); err != nil || f.Server != "http://from-named" || f.Token != "" {
			t.Errorf("a file named by %s: server %q, token set %t, %v; want the named file alone", name, f.Server, f.Token != "", err)
		}
	}

	const key = "a-key-no-error-may-hold"
	for name, body := range map[string]string{"READ_ONLY": "SERVER=" + testServer + "\nREAD_ONLY=true\n", "ENABLE_WRITES": "ENABLE_WRITES=true\nTOKEN=" + key + "\n"} {
		wrong := t.TempDir()
		path := write(t, wrong, ".abs-mcp", body)
		if _, err := load(t, wrong, nil); err == nil || !strings.Contains(err.Error(), name+" in "+path+" names no setting") || strings.Contains(err.Error(), key) {
			t.Errorf("a file holding %s: %v, want the start stopped naming it and the file", name, err)
		}
	}

	// a line that cannot be read is said to be wrong without being repeated: it may be the one holding the API key
	bad := t.TempDir()
	path := write(t, bad, ".abs-mcp", "SERVER="+testServer+"\n"+key+"\n")
	if _, err := load(t, bad, nil); err == nil || !strings.Contains(err.Error(), "line 2 of "+path) || !strings.Contains(err.Error(), "each line is NAME=value") || strings.Contains(err.Error(), key) {
		t.Errorf("a line that cannot be read: %v", err)
	}
}

// An Audiobookshelf reached over plain http is refused, as the API key would cross the network where anything on the way can read it, and the refusal
// says how to allow it: for that server alone with --allow-http-for, or any with --allow-http. One on this machine needs nothing said.
func TestPlainHTTPIsRefusedUnlessAllowed(t *testing.T) {
	t.Parallel()

	const plain, place, secret = "http://nas:13378", "nas:13378", testKey
	connect := func(env map[string]string, server string, args ...string) error {
		f, err := load(t, t.TempDir(), env, append([]string{"--server", server, "--token", secret}, args...)...)
		if err != nil {
			return err
		}
		_, err = f.NewClient()

		return err
	}

	if err := connect(nil, plain); !errors.Is(err, client.ErrPlainHTTP) || !strings.Contains(err.Error(), "--allow-http-for "+place+" (ABS_ALLOW_HTTP_FOR)") || strings.Contains(err.Error(), secret) {
		t.Errorf("plain http = %v, want it refused, saying how to allow it", err)
	}
	for _, allowed := range [][]string{{"--allow-http"}, {"--allow-http-for", place}, {"--allow-http-for", "http://elsewhere:9,http://" + place + "/"}} {
		if err := connect(nil, plain, allowed...); err != nil {
			t.Errorf("plain http with %q = %v", allowed, err)
		}
	}
	if err := connect(map[string]string{"ABS_ALLOW_HTTP_FOR": "elsewhere:9," + place}, plain); err != nil {
		t.Errorf("plain http with ABS_ALLOW_HTTP_FOR naming it = %v", err)
	}
	if err := connect(nil, plain, "--allow-http-for", "nas:13379"); !errors.Is(err, client.ErrPlainHTTP) {
		t.Errorf("plain http with --allow-http-for naming another = %v, want it refused", err)
	}
	if err := connect(nil, plain, "--allow-http", "--allow-http-for", place); err == nil || !strings.Contains(err.Error(), "narrows nothing") {
		t.Errorf("--allow-http beside --allow-http-for = %v, want it refused", err)
	}
	if err := connect(nil, "http://127.0.0.1:9"); err != nil {
		t.Errorf("plain http on this machine = %v", err)
	}
}

// NewClient is where a missing server or token is caught, before anything tries to talk to Audiobookshelf.
func TestNewClientValidation(t *testing.T) {
	t.Parallel()

	if _, err := (&FlagData{}).NewClient(); err == nil {
		t.Error("a client with no server should be refused")
	}
	if _, err := (&FlagData{Server: testServer}).NewClient(); err == nil {
		t.Error("a client with no token should be refused")
	}
	if _, err := (&FlagData{Server: "nas", Token: "t"}).NewClient(); err == nil {
		t.Error("a server url with no scheme should be refused")
	}
	if _, err := (&FlagData{Server: testServer, Token: "t"}).NewClient(); err != nil {
		t.Errorf("a complete configuration was refused: %v", err)
	}
}
