package main

import (
	"bytes"
	"encoding/base64"
	"image"
	"testing"
)

// The built program has to read the covers it audits. The tools' own tests load the JPEG and PNG readers themselves, so only a test here, in
// the package the program is built from, sees what it can really read; for two months it read none.
func TestCoversCanBeRead(t *testing.T) {
	t.Parallel()

	covers := map[string]string{
		"jpeg": "/9j/4AAQSkZJRgABAgAAAQABAAD//gAPTGF2YzYzLjEuMTAyAP/bAEMACD4+ST5JVVVVVVVVZF1kaGhoZGRkZGhoaHBwcIODg3BwcGhocHB8fIODj5OPh4eDh5OTm5uburqystnZ4P/////EAEoAAQAAAAAAAAAAAAAAAAAAAAABAQAAAAAAAAAAAAAAAAAAAAAQAQAAAAAAAAAAAAAAAAAAAAARAQAAAAAAAAAAAAAAAAAAAAD/wAARCAABAAEDASIAAhEAAxEA/9oADAMBAAIRAxEAPwAAD//Z",
		"png":  "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADElEQVR4nGNgYGAAAAAEAAH2FzhVAAAAAElFTkSuQmCC",
	}

	for format, b64 := range covers {
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			t.Fatalf("the %s cover: %v", format, err)
		}

		if _, got, err := image.DecodeConfig(bytes.NewReader(raw)); err != nil || got != format {
			t.Errorf("a %s cover reads as %q: %v", format, got, err)
		}
	}
}
