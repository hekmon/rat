package connect

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"testing"
)

// TestDownload guards a download as ratd sends it: a GET of DownloadPath with the path encoded;
// the permission bits and size from its headers, before the bytes; the bytes whole, complete
// without the Rat-Error trailer.
func TestDownload(t *testing.T) {
	content := bytes.Repeat([]byte("data\n"), 100_000)
	server, client := fakeRatd(t, func(w http.ResponseWriter, r *http.Request) {
		if path, err := DecodePath(r.Header.Get(HeaderPath)); r.Method != http.MethodGet || r.URL.Path != DownloadPath ||
			err != nil || path != "~/my dir/app.bin" {
			t.Errorf("unexpected request: %s %s, path %q, %v", r.Method, r.URL.Path, path, err)
		}
		w.Header().Set(HeaderVersion, "v1")
		w.Header().Set(HeaderMode, "0750")
		w.Header().Set(HeaderSize, strconv.Itoa(len(content)))
		w.Header().Set("Trailer", HeaderError)
		_, _ = w.Write(content)
	})
	d, err := StartDownload(context.Background(), client, server, "~/my dir/app.bin", DownloadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if d.Mode != 0o750 || d.Size != int64(len(content)) {
		t.Errorf("expected the mode 0750 and the size, got %v, %d", d.Mode, d.Size)
	}
	var written bytes.Buffer
	if n, err := d.WriteTo(&written); err != nil || n != int64(len(content)) || !bytes.Equal(written.Bytes(), content) {
		t.Errorf("expected the file whole, got %d bytes, %v", n, err)
	}
}

// TestDownloadFailed guards the failures of a download: refused by ratd from the start (a Refusal
// with its sentence), a ratd older than the transfers (a 404 without its version), the file
// changed while ratd read it (the Rat-Error trailer, a Refusal of status 200), a body cut short,
// and fewer bytes than the size told (a TransferError of kind ErrCut, its reason read apart: what
// the system gave, or how short the body came).
func TestDownloadFailed(t *testing.T) {
	server, client := fakeRatd(t, func(w http.ResponseWriter, r *http.Request) {
		path, _ := DecodePath(r.Header.Get(HeaderPath))
		switch path {
		case "/old":
			http.NotFound(w, r)
			return
		case "/refused":
			w.Header().Set(HeaderVersion, "v1")
			http.Error(w, "/refused is a directory, not a file.", http.StatusConflict)
			return
		}
		w.Header().Set(HeaderVersion, "v1")
		w.Header().Set(HeaderMode, "0644")
		w.Header().Set(HeaderSize, "1000")
		w.Header().Set("Trailer", HeaderError)
		switch path {
		case "/changed":
			_, _ = w.Write(bytes.Repeat([]byte("x"), 1000))
			w.Header().Set(HeaderError, "/changed changed while it was read.")
		case "/cut":
			_, _ = w.Write(bytes.Repeat([]byte("x"), 500))
			http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		case "/short":
			_, _ = w.Write(bytes.Repeat([]byte("x"), 500))
		}
	})
	if _, err := StartDownload(context.Background(), client, server, "/old", DownloadOptions{}); !errors.Is(err, ErrNoTransfers) {
		t.Errorf("a 404 without the version: expected ErrNoTransfers, got %v", err)
	}
	var refused *Refusal
	var failed *TransferError
	if _, err := StartDownload(context.Background(), client, server, "/refused", DownloadOptions{}); !errors.As(err, &refused) ||
		refused.Status != http.StatusConflict || refused.Text != "/refused is a directory, not a file." {
		t.Errorf("expected a refusal with the sentence of ratd, got %v", err)
	}
	for path, expected := range map[string]func(error) bool{
		"/changed": func(err error) bool {
			return errors.As(err, &refused) && refused.Status == http.StatusOK && refused.Text == "/changed changed while it was read."
		},
		"/cut": func(err error) bool {
			return errors.Is(err, ErrCut) && errors.As(err, &failed) && errors.Is(failed.Reason, io.ErrUnexpectedEOF)
		},
		"/short": func(err error) bool {
			return errors.Is(err, ErrCut) && errors.As(err, &failed) && failed.Reason.Error() == "500 bytes received of 1000"
		},
	} {
		d, err := StartDownload(context.Background(), client, server, path, DownloadOptions{})
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if _, err = d.WriteTo(io.Discard); !expected(err) {
			t.Errorf("%s: unexpected error %v", path, err)
		}
		_ = d.Close()
	}
}

// TestDownloadRead guards a download read as an io.Reader, as a reader of a pipe takes it at its own
// pace: io.EOF only once the file came whole, its bytes all read; otherwise the errors WriteTo fails
// with, a body cut short or shorter than the size told a TransferError of kind ErrCut, the trailer
// telling a failure a Refusal of status 200, each after the bytes that came; and every read after
// the end returning the same error again.
func TestDownloadRead(t *testing.T) {
	content := bytes.Repeat([]byte("data\n"), 100_000)
	server, client := fakeRatd(t, func(w http.ResponseWriter, r *http.Request) {
		path, _ := DecodePath(r.Header.Get(HeaderPath))
		w.Header().Set(HeaderVersion, "v1")
		w.Header().Set(HeaderMode, "0644")
		size := len(content)
		if path != "/whole" {
			size = 1000
		}
		w.Header().Set(HeaderSize, strconv.Itoa(size))
		w.Header().Set("Trailer", HeaderError)
		switch path {
		case "/whole":
			_, _ = w.Write(content)
		case "/changed":
			_, _ = w.Write(bytes.Repeat([]byte("x"), 1000))
			w.Header().Set(HeaderError, "/changed changed while it was read.")
		case "/cut":
			_, _ = w.Write(bytes.Repeat([]byte("x"), 500))
			http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		case "/short":
			_, _ = w.Write(bytes.Repeat([]byte("x"), 500))
		}
	})
	var refused *Refusal
	var failed *TransferError
	for _, tc := range []struct {
		path     string
		received int
		expected func(error) bool
	}{
		{"/whole", len(content), func(err error) bool { return err == io.EOF }},
		{"/changed", 1000, func(err error) bool {
			return errors.As(err, &refused) && refused.Status == http.StatusOK &&
				refused.Text == "/changed changed while it was read."
		}},
		{"/cut", 500, func(err error) bool {
			return errors.Is(err, ErrCut) && errors.As(err, &failed) && errors.Is(failed.Reason, io.ErrUnexpectedEOF)
		}},
		{"/short", 500, func(err error) bool {
			return errors.Is(err, ErrCut) && errors.As(err, &failed) && failed.Reason.Error() == "500 bytes received of 1000"
		}},
	} {
		d, err := StartDownload(context.Background(), client, server, tc.path, DownloadOptions{})
		if err != nil {
			t.Fatalf("%s: %v", tc.path, err)
		}
		// small reads, the way a reader taking the stream at its pace reads it
		var got bytes.Buffer
		buf := make([]byte, 4096)
		for {
			n, err := d.Read(buf)
			got.Write(buf[:n])
			if err != nil {
				if !tc.expected(err) {
					t.Errorf("%s: unexpected end %v", tc.path, err)
				}
				break
			}
		}
		if got.Len() != tc.received {
			t.Errorf("%s: expected %d bytes before the end, got %d", tc.path, tc.received, got.Len())
		}
		if tc.path == "/whole" && !bytes.Equal(got.Bytes(), content) {
			t.Errorf("%s: expected the file whole and in order", tc.path)
		}
		if n, err := d.Read(buf); n != 0 || !tc.expected(err) {
			t.Errorf("%s: expected the same end again, got %d, %v", tc.path, n, err)
		}
		_ = d.Close()
	}
}
