package server

import (
	"bytes"
	"context"
	"encoding/json"
	"image/color"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/abjelosevic88/pocket-homelab-photo-lab/internal/config"
)

// fakePhotos is a Pocket Photos that speaks only its library contract
// (photos/v1): the old /api/v1/immich routes are gone, as on a native library.
type fakePhotos struct {
	mu       sync.Mutex
	seen     []string
	upload   map[string]string // multipart fields and the file's name
	uploaded []byte
	stack    map[string]any
}

const heicID, editID = "aaaaaaaa-0000-4000-8000-000000000001", "bbbbbbbb-0000-4000-8000-000000000002"

func (f *fakePhotos) handler(t *testing.T, preview []byte) http.Handler {
	asset := map[string]any{"id": heicID, "kind": "image", "name": "IMG_0001.HEIC", "mime": "image/heic", "taken_at": "2024-06-14T18:20:00", "favorite": true,
		"width": 4032, "height": 3024, "place": map[string]any{"city": "Makarska", "country": "Croatia"}, "camera": map[string]any{"make": "Apple", "model": "iPhone 15"}}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.seen = append(f.seen, r.Method+" "+r.URL.RequestURI())
		f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer photos-token" {
			w.WriteHeader(401)
			return
		}
		switch p := r.URL.Path; {
		case strings.HasPrefix(p, "/api/v1/immich/"):
			w.WriteHeader(http.StatusGone)
		case r.Method == "POST" && p == "/api/v1/photos/search":
			var q map[string]any
			_ = json.NewDecoder(r.Body).Decode(&q)
			if q["kind"] != "image" || q["details"] != true {
				t.Errorf("search asked %v", q)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{asset, map[string]any{"id": editID, "kind": "video", "name": "clip.mov"}}, "next": "m2"})
		case r.Method == "GET" && p == "/api/v1/photos/assets/"+heicID:
			_ = json.NewEncoder(w).Encode(asset)
		case p == "/api/v1/photos/assets/"+heicID+"/original":
			// a HEIC the browser can't open
			_, _ = w.Write(append([]byte("\x00\x00\x00\x18ftypheic"), make([]byte, 64)...))
		case p == "/api/v1/photos/assets/"+heicID+"/thumbnail":
			if r.URL.Query().Get("size") != "fullsize" {
				w.WriteHeader(404)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(preview)
		case r.Method == "POST" && p == "/api/v1/photos/assets":
			mr, err := r.MultipartReader()
			if err != nil {
				t.Errorf("upload: %v", err)
				return
			}
			fields := map[string]string{}
			var order []string
			for {
				part, err := mr.NextPart()
				if err != nil {
					break
				}
				b, _ := io.ReadAll(part)
				order = append(order, part.FormName())
				if part.FileName() != "" {
					fields["filename"] = part.FileName()
					f.uploaded = b
				} else {
					fields[part.FormName()] = string(b)
				}
			}
			if len(order) == 0 || order[len(order)-1] != "file" {
				t.Errorf("the file must come after the dates: %v", order)
			}
			f.upload = fields
			w.WriteHeader(201)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": editID})
		case r.Method == "POST" && p == "/api/v1/photos/stacks":
			_ = json.NewDecoder(r.Body).Decode(&f.stack)
			w.WriteHeader(201)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "cccccccc-0000-4000-8000-000000000003", "primary_id": editID, "ids": []string{editID, heicID}})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(404)
		}
	})
}

// Photo Lab picks, imports and saves through Pocket Photos' library contract
// only: a HEIC comes in as the library's full-size picture, the edit goes back
// as a new photo stacked on its original.
func TestPhotosThroughTheLibraryContract(t *testing.T) {
	preview := testPNG(48, 32, color.RGBA{200, 120, 40, 255})
	fake := &fakePhotos{}
	ph := httptest.NewServer(fake.handler(t, preview))
	defer ph.Close()
	a := newApp(t, func(c *config.Config) {})
	ctx := context.Background()
	st, _ := a.st.GetSettings(ctx, a.ids["Alice"])
	st.PhotosMode, st.PhotosURL, st.PhotosToken = modeDirect, ph.URL, "photos-token"
	if err := a.st.SaveUserSettings(ctx, a.ids["Alice"], st); err != nil {
		t.Fatal(err)
	}

	// picking: pictures only, with the place and the next page
	m := a.expect(200, a.alice, "GET", "/api/v1/sources/photos?q=beach", nil)
	items, _ := m["items"].([]any)
	if len(items) != 1 || m["next"] != "m2" {
		t.Fatalf("picker: %v", m)
	}
	it := items[0].(map[string]any)
	if it["name"] != "IMG_0001.HEIC" || it["place"] != "Makarska, Croatia" || it["taken_at"] != "2024-06-14T18:20:00" || it["favorite"] != true || it["mime"] != "image/heic" {
		t.Fatalf("picker item: %v", it)
	}

	// importing a HEIC: the original can't be opened, so the full-size picture
	m = a.expect(200, a.alice, "POST", "/api/v1/images/import", map[string]any{"source": "photos", "ids": []string{heicID}})
	id := firstID(t, m)
	img := a.expect(200, a.alice, "GET", "/api/v1/images/"+itoa(id), nil)["image"].(map[string]any)
	if img["taken_at"] != "2024-06-14T18:20:00" || !strings.Contains(img["camera"].(string), "iPhone 15") {
		t.Fatalf("imported: %v", img)
	}
	joined := strings.Join(fake.seen, "\n")
	if !strings.Contains(joined, "/thumbnail?size=fullsize") {
		t.Fatalf("no full-size picture asked for:\n%s", joined)
	}

	// saving back: a new photo (dates, then the file) stacked on the original
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	meta, _ := json.Marshal(map[string]any{"image_id": id, "destination": "photos", "format": "png", "name": "beach-edited", "width": 48, "height": 32})
	_ = mw.WriteField("meta", string(meta))
	fw, _ := mw.CreateFormFile("file", "beach-edited.png")
	_, _ = fw.Write(preview)
	_ = mw.Close()
	req, _ := http.NewRequest("POST", a.url+"/api/v1/exports", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if code, raw := a.do(a.alice, req); code != 200 {
		t.Fatalf("export: %d %s", code, raw)
	}
	if fake.upload["filename"] != "beach-edited.png" || !strings.HasPrefix(fake.upload["taken"], "2024-06-14T") || fake.upload["modified"] == "" || !bytes.Equal(fake.uploaded, preview) {
		t.Fatalf("upload: %v", fake.upload)
	}
	ids, _ := fake.stack["ids"].([]any)
	if len(ids) != 2 || ids[0] != editID || ids[1] != heicID || fake.stack["primary_id"] != editID {
		t.Fatalf("stack: %v", fake.stack)
	}
	if strings.Contains(strings.Join(fake.seen, "\n"), "/api/v1/immich/") {
		t.Fatalf("Photo Lab still calls the old routes:\n%s", strings.Join(fake.seen, "\n"))
	}
}
