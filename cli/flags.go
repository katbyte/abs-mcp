package cli

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/katbyte/abs-mcp/sdk/abs"
	"github.com/katbyte/abs-mcp/tools"
	"github.com/katbyte/go-kt/clog"
	"github.com/katbyte/go-kt/mcp/registry"
	"github.com/katbyte/go-kt/mcp/server"
	"github.com/katbyte/go-kt/settings"
	"github.com/katbyte/pandorest/client"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

const (
	toolName = "abs-mcp"
	// envPrefix starts every environment variable the tool reads: ABS_SERVER for --server
	envPrefix = "ABS"
)

// FlagData is every setting the tool takes. The command line fills what was typed, and load the rest from the environment and the settings file.
type FlagData struct {
	Server      string
	Token       string
	Providers   []string
	AuditSkip   []string
	ProviderTag string
	// Plain is how far Audiobookshelf may be reached over plain http
	Plain settings.PlainHTTP

	// Tools is which tools a session gets and Serve is how the server is reached: the settings every server shares, declared by go-kt
	Tools registry.Selection
	Serve server.Options

	// flags holds every setting, and from says where one not typed comes from
	flags *pflag.FlagSet
	from  settings.From
}

func configureFlags(root *cobra.Command) *FlagData {
	pflags := root.PersistentFlags()
	f := &FlagData{Plain: settings.PlainHTTP{Server: "Audiobookshelf", Secret: "the API key"}, Serve: server.Options{Name: toolName, EnvPrefix: envPrefix}, flags: pflags, from: settings.From{Prefix: envPrefix, File: "." + toolName}}

	pflags.StringVarP(&f.Server, "server", "s", "", "the Audiobookshelf server url, e.g. https://nas:13378")
	pflags.StringVarP(&f.Token, "token", "t", "", "an Audiobookshelf API key (consider exporting to ABS_TOKEN instead)")
	pflags.StringSliceVar(&f.Providers, "providers", nil, "metadata providers to ask in order when a call names none, the store the books were bought from first: audible.ca,audible (default: the library's own provider)")
	pflags.StringSliceVar(&f.AuditSkip, "audit-skip", nil, "audit rules to leave out, for a library filed another way: "+auditRulesHelp())
	pflags.StringVar(&f.ProviderTag, "provider-tag", "zz-provider:", "prefix of the tag that records which store a match came from (zz-provider:audible.ca, sorted last in the tag list); off writes none")

	settings.PlainHTTPFlags(pflags, &f.Plain)
	registry.Flags(pflags, &f.Tools, "groups of tools to register: all, core (default), curation, listening, podcasts, organise, admin, or a resource family like item (core is always included)")
	server.Flags(pflags, &f.Serve)
	settings.Flags(pflags, f.from)

	return f
}

// load fills every setting not typed on the command line from the environment, or else from the settings file. A command that reads a setting calls
// it first; one that reads none, as version, still runs beside a settings file that is wrong. A setting that is wrong is said alone, with no list of
// every flag after it.
func (f *FlagData) load(cmd *cobra.Command) error {
	err := settings.Load(f.flags, f.from)
	if err == nil {
		err = f.Plain.Check(f.from)
	}
	if err != nil {
		cmd.SilenceUsage = true

		return err
	}

	return nil
}

// NewClient is the client for the configured server and key, logging what it sends, or which setting is missing.
func (f *FlagData) NewClient() (*abs.Client, error) {
	switch {
	case f.Server == "":
		return nil, errors.New("server URL is required (--server / ABS_SERVER)")
	case f.Token == "":
		return nil, errors.New("API key is required (--token / ABS_TOKEN)")
	}

	opts := []client.Option{client.WithLog(clog.Log), client.WithPlainHTTPFor(f.Plain.For...)}
	if f.Plain.Allow {
		opts = append(opts, client.WithPlainHTTP())
	}

	c, err := abs.New(f.Server, f.Token, opts...)
	if errors.Is(err, client.ErrPlainHTTP) {
		return nil, fmt.Errorf("%w; %s", err, f.Plain.Hint(f.from, f.Server))
	}

	return c, err
}

// DefaultToolsets is what the binary registers when neither --toolsets nor --allow-tools is given: enough to find things and read them, and nothing
// that writes. The whole surface is around 12,000 tokens of tool definitions before a question is asked, which is a poor thing to spend a client's
// context on by default. Ask for more with --toolsets, or --toolsets all for everything.
var DefaultToolsets = []string{"core"}

// ToolOptions maps the flags onto the tool registration options. An allow list with no --toolsets is the whole choice: it already says which tools to
// load, so the default set is not added to it. Beside --toolsets it adds its tools to the sets. A session only reads unless --enable-write says
// otherwise.
func (f *FlagData) ToolOptions() (tools.Options, error) {
	if err := f.Tools.Check(envPrefix); err != nil {
		return tools.Options{}, err
	}
	sel := f.Tools.WithDefaultSets(DefaultToolsets...)

	return tools.Options{
		EnableWrite:  sel.EnableWrite,
		EnableDelete: sel.EnableDelete,
		Ask:          sel.Ask,
		Toolsets:     sel.Toolsets,
		Allow:        sel.Allow,
		Deny:         sel.Deny,
		ProviderTag:  f.ProviderTag,
		Providers:    f.Providers,
		AuditSkip:    f.AuditSkip,
	}, nil
}

// auditRulesHelp lists the audit rules --audit-skip takes, each with what it reports.
func auditRulesHelp() string {
	rules := make([]string, 0, len(tools.AuditRules))
	for _, name := range slices.Sorted(maps.Keys(tools.AuditRules)) {
		rules = append(rules, name+" ("+tools.AuditRules[name]+")")
	}
	return strings.Join(rules, "; ")
}
