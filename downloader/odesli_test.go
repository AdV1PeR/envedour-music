package downloader

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const odesliFixture = `<!doctype html><html><body>
<script id="__NEXT_DATA__" type="application/json">{"props":{"pageProps":{"error":{"statusCode":0},"pageData":{"entityData":{"title":"KICK BACK","artistName":"Kenshi Yonezu","thumbnailUrl":"https://i.scdn.co/image/abc","duration":193495,"type":"song","isrc":"JPU902203702","id":"abc123"}}}}}</script>
</body></html>`

func TestOdesliResolveSongParsesEntityData(t *testing.T) {
	var requested string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested = r.URL.Path
		_, _ = w.Write([]byte(odesliFixture))
	}))
	defer server.Close()

	client := NewOdesliClient()
	client.baseURL = server.URL + "/"
	client.client = server.Client()

	song, err := client.ResolveSong("https://www.deezer.com/track/1946911957")
	if err != nil {
		t.Fatalf("ResolveSong: %v", err)
	}
	if song.Title != "KICK BACK" || song.Artist != "Kenshi Yonezu" {
		t.Fatalf("wrong metadata: %+v", song)
	}
	if song.DurationMs != 193495 {
		t.Fatalf("duration = %d, want 193495", song.DurationMs)
	}
	if song.Type != "song" || song.ThumbnailURL == "" {
		t.Fatalf("unexpected song: %+v", song)
	}
	if !strings.HasSuffix(requested, "/https:/www.deezer.com/track/1946911957") &&
		!strings.HasSuffix(requested, "/https://www.deezer.com/track/1946911957") {
		t.Fatalf("unexpected request path: %q", requested)
	}
}

func TestOdesliResolveSongRejectsPageErrorsAndEmptyMetadata(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<!doctype html><script id="__NEXT_DATA__" type="application/json">{"props":{"pageProps":{"error":{"statusCode":404}}}}</script>`))
	}))
	defer server.Close()

	client := NewOdesliClient()
	client.baseURL = server.URL + "/"
	client.client = server.Client()

	if _, err := client.ResolveSong("https://example.com/x"); err == nil {
		t.Fatal("expected an error for a song.link page error")
	}

	client.baseURL = server.URL + "/"
	client2 := NewOdesliClient()
	client2.baseURL = server.URL + "/"
	client2.client = server.Client()

	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<!doctype html><script id="__NEXT_DATA__" type="application/json">{"props":{"pageProps":{"error":{"statusCode":0},"pageData":{"entityData":{}}}}}</script>`))
	}))
	defer broken.Close()
	client2.baseURL = broken.URL + "/"

	if _, err := client2.ResolveSong("https://example.com/x"); err == nil {
		t.Fatal("expected an error for empty entity data")
	}
}
