package tools

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	mcpregistry "github.com/katbyte/go-kt/mcp/registry"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// askingSession is a session of every tool the options load, to a client that answers each question it is asked with reply, or one that cannot be
// asked when reply is empty. questions is what it has been asked so far.
func askingSession(t *testing.T, f *fakeABS, opts Options, reply string) (cs *mcp.ClientSession, questions func() []string) {
	t.Helper()

	srv := newServer()
	opts.Toolsets = []string{mcpregistry.All}
	if _, err := RegisterAll(srv, f.gen(t), opts); err != nil {
		t.Fatal(err)
	}

	st, ct := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(context.Background(), st, nil); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var put []string
	var client *mcp.ClientOptions
	if reply != "" {
		client = &mcp.ClientOptions{ElicitationHandler: func(_ context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			mu.Lock()
			defer mu.Unlock()
			put = append(put, req.Params.Message)

			return &mcp.ElicitResult{Action: reply}, nil
		}}
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "c", Version: "0"}, client).Connect(context.Background(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })

	return cs, func() []string {
		mu.Lock()
		defer mu.Unlock()

		return slices.Clone(put)
	}
}

// refusal calls a tool and gives what it was refused with, or nothing when it ran.
func refusal(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) string {
	t.Helper()

	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		return ""
	}
	said := []string{"refused"}
	for _, c := range res.Content {
		if text, ok := c.(*mcp.TextContent); ok {
			said = append(said, text.Text)
		}
	}

	return strings.Join(said, ": ")
}

// With Ask, each call of a tool that changes runs only once the person at the client says yes to it, and the question shows what it was called with,
// a password hidden. A tool that only reads is not asked about.
func TestAsk(t *testing.T) {
	t.Parallel()

	account := map[string]any{"username": "reader", "password": "s3cret-pw", "libraries": []any{"books"}}
	for _, reply := range []string{"accept", "decline", "cancel"} {
		t.Run(reply, func(t *testing.T) {
			t.Parallel()

			f := newFakeABS(t)
			oneLibrary(f)
			f.json("POST /api/users", `{"user":{"id":"`+readerID+`","username":"reader","type":"user","isActive":true,"librariesAccessible":["`+libID+`"],"permissions":{"download":true,"accessAllLibraries":false,"accessAllTags":true,"accessExplicitContent":false}}}`)
			cs, questions := askingSession(t, f, Options{EnableWrite: true, Ask: true}, reply)

			if said := refusal(t, cs, "library_list", nil); said != "" || len(questions()) != 0 {
				t.Errorf("a read was %q, and asked about %d times", said, len(questions()))
			}

			said := refusal(t, cs, "user_create", account)
			put := questions()
			if len(put) != 1 || !strings.Contains(put[0], "run user_create?") || !strings.Contains(put[0], "username: reader") || strings.Contains(put[0], "s3cret-pw") {
				t.Errorf("the question = %q, want one naming the tool and what it was called with, the password hidden", put)
			}

			sent := len(f.requests("/api/users"))
			if reply == "accept" {
				if said != "" || sent != 1 {
					t.Errorf("said yes: %q, %d sent, want the account made", said, sent)
				}

				return
			}
			if !strings.Contains(said, "did not say yes") || sent != 0 {
				t.Errorf("said %s: %q, %d sent, want it refused and nothing sent", reply, said, sent)
			}
		})
	}
}

// A tool that waits for confirm on some calls only says which of its calls only show what they would do.
func TestWhatIsAskedAboutWithoutConfirm(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		say     sayBeforeAsk
		sent    string
		preview bool
	}{
		{embedAsked, `{"item":"dune"}`, false},
		{embedAsked, `{"item":"dune","backup":true}`, false},
		{embedAsked, `{"item":"dune","m4b":true}`, true},
		{embedAsked, `{"item":"dune","m4b":true,"cancel":true}`, false},
		{embedAsked, `{"item":"dune","m4b":true,"confirm":true}`, false},
		{renameAsked, `{"field":"tags","from":"scifi","to":"Science Fiction"}`, false},
		{renameAsked, `{"field":"tags","from":"scifi","remove":true}`, true},
		{renameAsked, `{"field":"tags","from":"scifi","remove":true,"confirm":true}`, false},
	} {
		// as the registry reads a call: one without confirm only shows what it would do
		got, err := tc.say(t.Context(), mcpregistry.AskedCall{Arguments: []byte(tc.sent), Preview: !strings.Contains(tc.sent, `"confirm":true`)})
		if err != nil || got.Preview != tc.preview {
			t.Errorf("%s: preview %v, %v, want %v", tc.sent, got.Preview, err, tc.preview)
		}
	}
}

// A client that cannot ask its user is refused a tool that asks, and nothing is sent.
func TestAskNeedsAClientThatAsks(t *testing.T) {
	t.Parallel()

	f := newFakeABS(t)
	oneLibrary(f)
	cs, _ := askingSession(t, f, Options{EnableWrite: true, Ask: true}, "")
	if said := refusal(t, cs, "user_create", map[string]any{"username": "reader", "libraries": []any{"books"}}); !strings.Contains(said, "cannot ask its user") {
		t.Errorf("a client that cannot ask was told %q", said)
	}
	if n := len(f.requests("/api/users")); n != 0 {
		t.Errorf("%d accounts were made for a client that cannot ask", n)
	}
}
