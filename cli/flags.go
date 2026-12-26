package cli

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/katbyte/abs-mcp/sdk/abs"
	"github.com/katbyte/abs-mcp/tools"
	"github.com/katbyte/go-kt/clog"
	"github.com/katbyte/pandorest/client"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

type FlagData struct {
	Server       string   `mapstructure:"server"`
	Token        string   `mapstructure:"token"`
	AllowHTTP    bool     `mapstructure:"allow-http"`
	ReadOnly     bool     `mapstructure:"read-only"`
	EnableWrite  bool     `mapstructure:"enable-write"`
	EnableDelete bool     `mapstructure:"enable-delete"`
	Ask          bool     `mapstructure:"ask"`
	Toolsets     []string `mapstructure:"toolsets"`
	AllowTools   []string `mapstructure:"allow-tools"`
	DenyTools    []string `mapstructure:"deny-tools"`
	Listen       string   `mapstructure:"listen"`
	AuthToken    string   `mapstructure:"auth-token"`
	AllowNoAuth  bool     `mapstructure:"allow-no-auth"`
	ProviderTag  string   `mapstructure:"provider-tag"`
	Providers    []string `mapstructure:"providers"`
	AuditSkip    []string `mapstructure:"audit-skip"`
}

func configureFlags(root *cobra.Command) error {
	pflags := root.PersistentFlags()

	pflags.StringP("server", "s", "", "the Audiobookshelf server url, e.g. https://nas:13378")
	pflags.StringP("token", "t", "", "an Audiobookshelf API key (consider exporting to ABS_TOKEN instead)")
	pflags.Bool("allow-http", false, "talk to Audiobookshelf over plain http, which sends the API key where anything on the network can read it; one on this machine needs no flag")
	pflags.Bool("enable-write", false, "register the tools that change something; without it every tool only reads")
	pflags.Bool("enable-delete", false, "register the tools that delete items, episodes, authors, collections and playlists; needs --enable-write")
	pflags.Bool("ask", false, "ask the person at the client before each call of a tool that changes or deletes, refusing a client that cannot ask; needs --enable-write")
	pflags.Bool("read-only", false, "register only tools that never change anything: the default, said out loud, and refused beside --enable-write or --ask")
	pflags.StringSlice("toolsets", nil, "groups of tools to register: all, core (default), curation, listening, podcasts, organise, admin, or a resource family like item (core is always included)")
	pflags.StringSlice("allow-tools", nil, "register these tools as well as the toolsets asked for, or only these when no toolset is: names, prefix globs like library_*, or the essential preset")
	pflags.StringSlice("deny-tools", nil, "never register these tools, whatever asked for them: names or prefix globs like *_delete")
	pflags.String("listen", "", "serve MCP over HTTP on this address (e.g. :8080) instead of stdio")
	pflags.String("auth-token", "", "bearer token required on the HTTP endpoint (consider exporting to ABS_AUTH_TOKEN instead)")
	pflags.Bool("allow-no-auth", false, "serve HTTP with no bearer token: anyone who can reach the port can use every tool")
	pflags.StringSlice("providers", nil, "metadata providers to ask in order when a call names none, the store the books were bought from first: audible.ca,audible (default: the library's own provider)")
	pflags.StringSlice("audit-skip", nil, "audit rules to leave out, for a library filed another way: "+auditRulesHelp())
	pflags.String("provider-tag", "zz-provider:", "prefix of the tag that records which store a match came from (zz-provider:audible.ca, sorted last in the tag list); off writes none")

	// binding map for viper/pflag -> env
	m := map[string]string{ //nolint:gosec // G101: these are env var names, not credentials
		"server":        "ABS_SERVER",
		"token":         "ABS_TOKEN",
		"allow-http":    "ABS_ALLOW_HTTP",
		"read-only":     "ABS_READ_ONLY",
		"enable-write":  "ABS_ENABLE_WRITE",
		"enable-delete": "ABS_ENABLE_DELETE",
		"ask":           "ABS_ASK",
		"toolsets":      "ABS_TOOLSETS",
		"allow-tools":   "ABS_ALLOW_TOOLS",
		"deny-tools":    "ABS_DENY_TOOLS",
		"listen":        "ABS_LISTEN",
		"auth-token":    "ABS_AUTH_TOKEN",
		"allow-no-auth": "ABS_ALLOW_NO_AUTH",
		"provider-tag":  "ABS_PROVIDER_TAG",
		"providers":     "ABS_PROVIDERS",
		"audit-skip":    "ABS_AUDIT_SKIP",
	}

	for name, env := range m {
		if err := viper.BindPFlag(name, pflags.Lookup(name)); err != nil {
			return fmt.Errorf("error binding '%s' flag: %w", name, err)
		}

		if env != "" {
			if err := viper.BindEnv(name, env); err != nil {
				return fmt.Errorf("error binding '%s' to env '%s' : %w", name, env, err)
			}
		}
	}

	readConfigFiles()

	// a config file spells a setting the way the environment does, with or without the prefix - READ_ONLY or ABS_READ_ONLY for --read-only - and
	// viper only matches a key spelled as the flag is, so every two-word setting was ignored. Carried across as defaults, they still lose to a flag
	// or the environment.
	for name, env := range m {
		for _, alt := range []string{strings.ReplaceAll(name, "-", "_"), strings.ToLower(env)} {
			if alt != name && viper.InConfig(alt) {
				viper.SetDefault(name, viper.Get(alt))
				break
			}
		}
	}

	return nil
}

// readConfigFiles reads ~/.abs-mcp and then ./.abs-mcp over it, key by key: the home file holds the global settings and a project's file changes the
// ones it names. viper on its own reads only the first file it finds, so a project file that set one thing lost the server and key from home.
func readConfigFiles() {
	viper.SetConfigType("env")

	var files []string
	if home, err := os.UserHomeDir(); err == nil {
		files = append(files, filepath.Join(home, ".abs-mcp"))
	}
	if wd, err := os.Getwd(); err == nil && (len(files) == 0 || filepath.Join(wd, ".abs-mcp") != files[0]) {
		files = append(files, filepath.Join(wd, ".abs-mcp"))
	}

	read := false
	for _, f := range files {
		if _, err := os.Stat(f); err != nil {
			continue
		}
		viper.SetConfigFile(f)
		var err error
		if read {
			err = viper.MergeInConfig()
		} else {
			err = viper.ReadInConfig()
		}
		if err != nil {
			clog.Log.Errorf("Error reading config file %s: %s", f, unquoted(err))
			continue
		}
		read = true
	}
}

// GetFlags returns the fully populated FlagData.
// We must unmarshal from Viper instead of using globally bound pflags variables because pflags only parses command-line arguments. Viper merges
// environment variables (and config files) on top of the CLI flags.
func GetFlags() *FlagData {
	var f FlagData
	if err := viper.Unmarshal(&f); err != nil {
		clog.Log.Fatalf("failed to unmarshal configuration: %v", err)
	}

	return &f
}

// NewClient is the client for the configured server and key, logging what it sends, or which setting is missing.
func (f *FlagData) NewClient() (*abs.Client, error) {
	switch {
	case f.Server == "":
		return nil, errors.New("server URL is required (--server / ABS_SERVER)")
	case f.Token == "":
		return nil, errors.New("API key is required (--token / ABS_TOKEN)")
	}

	opts := []client.Option{client.WithLog(clog.Log)}
	if f.AllowHTTP {
		opts = append(opts, client.WithPlainHTTP())
	}

	c, err := abs.New(f.Server, f.Token, opts...)
	if errors.Is(err, client.ErrPlainHTTP) {
		return nil, fmt.Errorf("%w; --allow-http (ABS_ALLOW_HTTP=true) allows it, for an Audiobookshelf reached no other way", err)
	}

	return c, err
}

// DefaultToolsets is what the binary registers when neither --toolsets nor --allow-tools is given: enough to find things and read them, and nothing
// that writes. The whole surface is around 12,000 tokens of tool definitions before a question is asked, which is a poor thing to spend a client's
// context on by default. Ask for more with --toolsets, or --toolsets all for everything.
var DefaultToolsets = []string{"core"}

// check refuses flags that cannot go together, before anything is served or listed. A session only reads unless --enable-write says otherwise, so
// --read-only says what is already so, and is taken because the other katbyte MCP servers are started with it: beside --enable-write or --ask it is a
// contradiction.
func (f *FlagData) check() error {
	if f.ReadOnly && f.EnableWrite {
		return errors.New("--read-only and --enable-write contradict each other: give one")
	}
	if f.ReadOnly && f.Ask {
		return errors.New("--read-only and --ask contradict each other: give one")
	}

	return nil
}

// ToolOptions maps the flags onto the tool registration options. The default toolsets are for a binary told nothing about which tools it is to serve:
// an allow list with no toolsets beside it is only the tools it names.
func (f *FlagData) ToolOptions() tools.Options {
	sets := f.Toolsets
	if len(sets) == 0 && len(f.AllowTools) == 0 {
		sets = DefaultToolsets
	}

	return tools.Options{
		EnableWrite:  f.EnableWrite,
		EnableDelete: f.EnableDelete,
		Ask:          f.Ask,
		Toolsets:     sets,
		Allow:        f.AllowTools,
		Deny:         f.DenyTools,
		ProviderTag:  f.ProviderTag,
		Providers:    f.Providers,
		AuditSkip:    f.AuditSkip,
	}
}

// auditRulesHelp lists the audit rules --audit-skip takes, each with what it reports.
func auditRulesHelp() string {
	rules := make([]string, 0, len(tools.AuditRules))
	for _, name := range slices.Sorted(maps.Keys(tools.AuditRules)) {
		rules = append(rules, name+" ("+tools.AuditRules[name]+")")
	}
	return strings.Join(rules, "; ")
}

// aLine is how a config file's reader quotes a line it cannot read, which may be the one holding the API key.
var aLine = regexp.MustCompile("line `[^`]*`")

// unquoted is why a config file could not be read, without the line it could not read: the error says that line whole.
func unquoted(err error) string {
	said := err.Error()
	if !aLine.MatchString(said) {
		return said
	}

	return aLine.ReplaceAllString(said, "a line") + ": each line is NAME=value, a setting of two words written as the environment writes it, as AUTH_TOKEN"
}
