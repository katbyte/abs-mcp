package tools

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/katbyte/abs-mcp/sdk/abs"
)

// A library one item past a page is read in two pages, every item handed over once in order; one that stops early asks for no more.
func TestEachItemPagesAndStops(t *testing.T) {
	t.Parallel()

	total := sweepPageSize + 1
	f := newFakeABS(t)
	f.mux.HandleFunc("GET /api/libraries/{lib}/items", func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		rows := make([]string, 0, limit)
		for i := page * limit; i < min((page+1)*limit, total); i++ {
			rows = append(rows, fmt.Sprintf(`{"id":"i%d","libraryId":%q,"mediaType":"book","media":{"metadata":{"title":"Book %d"}}}`, i, libID, i))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"results":[%s],"total":%d,"limit":%d,"page":%d}`, strings.Join(rows, ","), total, limit, page)
	})
	gen := f.gen(t)

	var ids []abs.LibraryItemID
	if err := eachItem(t.Context(), gen, libID, abs.LibraryGetLibraryItemsOptions{}, func(it *abs.LibraryItemMinified) bool {
		ids = append(ids, it.Id)
		return true
	}); err != nil {
		t.Fatal(err)
	}
	if len(ids) != total || ids[0] != "i0" || ids[total-1] != abs.LibraryItemID(fmt.Sprintf("i%d", total-1)) {
		t.Errorf("read %d items, first %v, want %d from i0 to i%d", len(ids), ids[:min(len(ids), 1)], total, total-1)
	}
	if n := len(f.requests("/api/libraries/" + libID + "/items")); n != 2 {
		t.Errorf("asked for %d pages, want 2", n)
	}

	seen := 0
	if err := eachItem(t.Context(), gen, libID, abs.LibraryGetLibraryItemsOptions{}, func(*abs.LibraryItemMinified) bool {
		seen++
		return seen < 2
	}); err != nil {
		t.Fatalf("stopping early: %v", err)
	}
	if n := len(f.requests("/api/libraries/" + libID + "/items")); seen != 2 || n != 3 {
		t.Errorf("handed over %d items in %d pages all told, want 2 items and one more page", seen, n)
	}
}
