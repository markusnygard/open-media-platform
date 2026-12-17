package newscut

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/infantilo/openmediaplatform/orchestrator/internal/asset"
	"github.com/infantilo/openmediaplatform/orchestrator/internal/dbtest"
	"github.com/infantilo/openmediaplatform/orchestrator/internal/module"
	"github.com/infantilo/openmediaplatform/orchestrator/internal/modules/review"
)

// graphicFile: ProRes 4444 mit Alphakanal; linke Hälfte deckend mit Helligkeit 60+4n (Bild n; der große Schritt macht auch einen Versatz um ein Bild sichtbar), rechte Hälfte durchsichtig.
func graphicFile(t *testing.T, path string, frames int) {
	t.Helper()
	run(t, "ffmpeg", "-v", "error", "-y", "-f", "lavfi", "-i", "color=c=black:s=64x36:r=25,format=yuva444p10le,geq=lum='(60+N*4)*4':cb=512:cr=512:a='if(lt(X,32),1023,0)'",
		"-frames:v", fmt.Sprint(frames), "-c:v", "prores_ks", "-profile:v", "4444", "-alpha_bits", "16", path)
}

// half liest je Bild die mittlere Helligkeit der linken oder rechten Bildhälfte (ohne den Rand zur Mitte).
func half(t *testing.T, path, x string) []int {
	t.Helper()
	raw := run(t, "ffmpeg", "-v", "error", "-i", path, "-map", "0:v:0", "-vf", "crop=iw/4:ih:"+x+":0,scale=1:1:flags=area:out_range=tv", "-pix_fmt", "yuv420p", "-f", "rawvideo", "-fps_mode", "passthrough", "-")
	var out []int
	for i := 0; i+2 < len(raw); i += 3 {
		out = append(out, int(raw[i]))
	}
	return out
}

// Grafik liegt bildgenau über dem Bild: richtiges Grafikbild an der Sollposition, durchsichtige Stellen und Bilder
// außerhalb der Grafik unverändert — auch über Lücken, bei zwei Grafiken und über das Ende des Bildes hinaus.
func TestGraphicOverlayIsFrameAccurate(t *testing.T) {
	tl := needFFmpeg(t)
	dir := t.TempDir()
	a, g := filepath.Join(dir, "a.mp4"), filepath.Join(dir, "g.mov")
	numbered(t, a, 50, 30, "-c:v", "libx264", "-crf", "1", "-c:a", "aac")
	graphicFile(t, g, 20)
	src := map[string]Source{
		"asset:a": {Ref: "asset:a", Frames: 50, Rate: pal, HasVideo: true, AudioStreams: 1, Path: a, Width: 64, Height: 36},
		"gfx:1":   {Ref: "gfx:1", Frames: 20, Rate: pal, HasVideo: true, Path: g, Graphic: &Graphic{State: gfxReady}},
	}
	d := Doc{Clips: []Clip{
		{ID: "v", Track: TrackV, Ref: "asset:a", In: 0, Out: 40, At: 0},
		{ID: "g1", Track: TrackG, Ref: "gfx:1", In: 5, Out: 15, At: 7},
		{ID: "g2", Track: TrackG, Ref: "gfx:1", In: 0, Out: 20, At: 30, FadeIn: 5, FadeOut: 5},
	}}
	if p := Validate(d, pal, src); len(p) != 0 {
		t.Fatal(p)
	}
	for _, prof := range []string{"preview", "mp4", "mxf"} {
		w, h := 64, 36
		if prof == "mxf" {
			w, h = 1280, 720
		}
		out := filepath.Join(dir, "out."+map[string]string{"preview": "mp4", "mp4": "mp4", "mxf": "mxf"}[prof])
		args, err := buildRender(d, pal, w, h, renderProfiles[prof], src, out)
		if err != nil {
			t.Fatal(err)
		}
		if err := tl.run(context.Background(), "test", "", append([]string{"-y"}, args...)); err != nil {
			t.Fatal(prof, err)
		}
		left, right := half(t, out, "0"), half(t, out, "iw*3/4")
		if len(left) != 50 || len(right) != 50 {
			t.Fatalf("%s: %d Bilder", prof, len(left))
		}
		for i := range left {
			under := 16
			if i < 40 {
				under = 30 + i*2
			}
			want := under
			switch {
			case i >= 7 && i < 17:
				want = 60 + (i-7+5)*4
			case i >= 35 && i < 45:
				want = 60 + (i-30)*4
			case i >= 30: // Blende: zwischen Bild und Grafik
				lo, hi := min(under, 60+(i-30)*4), max(under, 60+(i-30)*4)
				if left[i] < lo-2 || left[i] > hi+2 {
					t.Errorf("%s Bild %d: Blende %d außerhalb %d–%d", prof, i, left[i], lo, hi)
				}
				want = left[i]
			}
			if !near(left[i], want) {
				t.Errorf("%s Bild %d: links %d, erwartet %d", prof, i, left[i], want)
			}
			if !near(right[i], under) {
				t.Errorf("%s Bild %d: rechts %d, erwartet %d (durchsichtig)", prof, i, right[i], under)
			}
		}
		if !near(left[30], 90) || left[49] > 50 {
			t.Errorf("%s: Blende beginnt/endet nicht durchsichtig (%d, %d)", prof, left[30], left[49])
		}
	}
}

func TestGraphicTrackRules(t *testing.T) {
	src := map[string]Source{
		"a": {Ref: "a", Frames: 100, Rate: pal, HasVideo: true, AudioStreams: 1},
		"g": {Ref: "g", Title: "Bauchbinde", Frames: 50, Rate: pal, HasVideo: true, Graphic: &Graphic{State: gfxRendering, Template: "bb", Data: map[string]json.RawMessage{"name": json.RawMessage(`"A"`)}}},
	}
	v := Clip{ID: "v", Track: TrackV, Ref: "a", Out: 100}
	if p := Validate(Doc{Clips: []Clip{v, {ID: "g", Track: TrackG, Ref: "g", Out: 50}}}, pal, src); len(p) != 0 {
		t.Fatalf("speichern muss auch während des Renderns gehen: %v", p)
	}
	for name, c := range map[string][]Clip{
		"Grafik auf V1":       {{ID: "g", Track: TrackV, Ref: "g", Out: 50}},
		"Grafik auf A1":       {{ID: "g", Track: TrackA1, Ref: "g", Out: 50}},
		"Film auf Grafikspur": {{ID: "g", Track: TrackG, Ref: "a", Out: 50}},
		"zu lang":             {{ID: "g", Track: TrackG, Ref: "g", Out: 51}},
		"Überlappung":         {{ID: "g", Track: TrackG, Ref: "g", Out: 50}, {ID: "h", Track: TrackG, Ref: "g", Out: 50, At: 49}},
	} {
		if p := Validate(Doc{Clips: c}, pal, src); len(p) == 0 {
			t.Errorf("%s: Problem erwartet", name)
		}
	}
	if p := graphicProblems(src); len(p) != 1 {
		t.Fatal(p)
	}
	d := Doc{Clips: []Clip{v, {ID: "g", Track: TrackG, Ref: "g", Out: 50, At: 10}}}
	if _, why := directPlayout(d, pal, src); len(why) == 0 {
		t.Fatal("mit Grafik nicht direkt sendbar")
	}
	b, _ := json.Marshal(buildOTIO("T", d, pal, src))
	for _, want := range []string{`"name":"V2"`, `"ografTemplate":"bb"`, `"ografData":{"name":"A"}`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("%s fehlt in %s", want, b)
		}
	}
	for _, c := range []struct {
		r    review.Rate
		w, h int
		want string
	}{{pal, 1920, 1080, "1080p25"}, {pal, 1280, 720, "1080p25"}, {review.Rate{Num: 50, Den: 1}, 3840, 2160, "2160p50"}, {pal, 1080, 1920, "1080x1920p25"},
		{pal, 1080, 1080, "1080x1080p25"}, {pal, 720, 576, ""}, {review.Rate{Num: 30000, Den: 1001}, 1920, 1080, ""}} {
		if got, err := graphicFormat(c.r, c.w, c.h); got != c.want || (err != nil) != (c.want == "") {
			t.Errorf("%+v: %q %v", c, got, err)
		}
	}
	got, _ := json.Marshal(withDefaults(json.RawMessage(`{"properties":{"name":{"default":"X"},"color":{"default":"#f00"},"box":{"type":"object","properties":{"w":{"default":3},"h":{"default":4}}}}}`),
		map[string]json.RawMessage{"name": json.RawMessage(`"A"`), "box": json.RawMessage(`{"w":9}`)}))
	if string(got) != `{"box":{"h":4,"w":9},"color":"#f00","name":"A"}` {
		t.Fatal(string(got))
	}
}

// fakeRenderer: Renderdienst-Attrappe mit Token-Prüfung; state steuert den Stand aller Aufträge.
type fakeRenderer struct {
	mu    sync.Mutex
	state string
	file  string
	last  map[string]any
}

func (f *fakeRenderer) set(state string) { f.mu.Lock(); f.state = state; f.mu.Unlock() }

func (f *fakeRenderer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer geheim" {
		w.WriteHeader(401)
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /api/graphics":
		fmt.Fprint(w, `[{"ref":"bb","name":"Bauchbinde","formats":["1080p25"],"schema":{"properties":{"name":{"default":"X"},"color":{"default":"#f00"}}}},{"ref":"hoch","name":"Hoch","formats":["1080x1920p25"]}]`)
	case "POST /api/preview":
		fmt.Fprint(w, "\x89PNG\r\n\x1a\nbild")
	case "POST /api/renders":
		_ = json.NewDecoder(r.Body).Decode(&f.last)
		w.WriteHeader(202)
		fmt.Fprint(w, `{"id":"R1","state":"queued"}`)
	case "GET /api/renders/R1":
		fmt.Fprintf(w, `{"id":"R1","state":%q,"error":"kaputt"}`, f.state)
	case "GET /api/renders/R1/files/graphic.mov":
		http.ServeFile(w, r, f.file)
	default:
		w.WriteHeader(404)
	}
}

// Vorlage wählen, Grafik beauftragen, speichern während des Renderns, Ausgabe erst danach, Neustart dazwischen.
func TestGraphicFromTemplateToRender(t *testing.T) {
	tl := needFFmpeg(t)
	db := dbtest.Open(t)
	reg := module.NewRegistry()
	if err := reg.Register(&Module{}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := reg.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	film, mov := filepath.Join(dir, "q.mp4"), filepath.Join(dir, "g.mov")
	numbered(t, film, 100, 20, "-c:v", "libx264", "-crf", "1", "-c:a", "aac")
	graphicFile(t, mov, 20)
	fr := &fakeRenderer{state: "running", file: mov}
	srv := httptest.NewServer(fr)
	defer srv.Close()

	var m *Module
	var mux *http.ServeMux
	start := func(url, token string) {
		m = &Module{DataDir: filepath.Join(dir, "data"), Assets: asset.NewStore(db), Media: &fakeMedia{path: film, t: tl, frames: 100}, GraphicsURL: url, GraphicsToken: token}
		mux = http.NewServeMux()
		if err := m.Mount(muxRoutes{mux}, module.Deps{DB: db}); err != nil {
			t.Fatal(err)
		}
		m.svc.gfx.poll = 20 * time.Millisecond
	}
	call := func(method, path, body string, want int) map[string]any {
		t.Helper()
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(method, "/api/v1/newscut"+path, strings.NewReader(body)))
		if w.Code != want {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		if strings.Contains(w.Body.String(), "geheim") {
			t.Fatal("Token in der Antwort")
		}
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return out
	}
	start("", "")
	id := call("POST", "/projects", `{"title":"Grafik","rate":{"num":25,"den":1},"width":320,"height":180}`, 201)["id"].(string)
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM newscut_projects WHERE id=$1`, id) })
	call("GET", "/projects/"+id+"/graphics/templates", "", 503)
	start("http://127.0.0.1:1", "geheim")
	call("GET", "/projects/"+id+"/graphics/templates", "", 502)
	start(srv.URL, "falsch")
	call("GET", "/projects/"+id+"/graphics/templates", "", 502)
	start(srv.URL+"/", "geheim")
	if l := call("GET", "/projects/"+id+"/graphics/templates", "", 200)["templates"].([]any); len(l) != 1 {
		t.Fatal("nur Vorlagen im Projektformat", l)
	}
	call("POST", "/projects/"+id+"/graphics/preview", `{"template":"bb"}`, 200)
	call("POST", "/projects/"+id+"/graphics/preview", `{"template":"hoch"}`, 422)
	call("POST", "/projects/"+id+"/graphics", `{"template":"hoch","frames":20}`, 422)
	call("POST", "/projects/"+id+"/graphics", `{"template":"bb","frames":0}`, 422)
	g := call("POST", "/projects/"+id+"/graphics", `{"template":"bb","data":{"name":"Anna"},"frames":20}`, 202)
	ref, gid := g["ref"].(string), strings.TrimPrefix(g["ref"].(string), "gfx:")
	if d := fr.last["data"].(map[string]any); d["name"] != "Anna" || d["color"] != "#f00" || fr.last["format"] != "1080p25" || g["title"] != "Anna · Bauchbinde" {
		t.Fatalf("%v %v", fr.last, g)
	}
	save := fmt.Sprintf(`{"title":"Grafik","revision":1,"doc":{"clips":[{"id":"v","track":"v","ref":"asset:q","in":0,"out":40,"at":0},{"id":"g","track":"g","ref":%q,"in":0,"out":20,"at":10}]}}`, ref)
	call("PUT", "/projects/"+id, save, 200)
	call("POST", "/projects/"+id+"/render/mp4", "", 422) // Grafik noch nicht fertig

	m.end() // Neustart während des Renderns
	start(srv.URL, "geheim")
	fr.set("done")
	wait := func(gid, want string) map[string]any {
		t.Helper()
		for i := 0; i < 250; i++ {
			s := call("GET", "/graphics/"+gid, "", 200)["graphic"].(map[string]any)
			if s["state"] == want {
				return s
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("Stand nicht erreicht:", want)
		return nil
	}
	wait(gid, gfxReady)
	rid := call("POST", "/projects/"+id+"/render/mp4", "", 202)["id"].(string)
	if ran, err := m.svc.runNextRender(ctx); !ran || err != nil {
		t.Fatal(ran, err)
	}
	r, err := m.svc.st.getRender(ctx, rid)
	if err != nil || r.State != "done" {
		t.Fatalf("%+v %v", r, err)
	}
	if l := half(t, r.Path, "0"); len(l) != 40 || !near(l[9], 38) || !near(l[10], 60) || !near(l[29], 136) || !near(l[30], 80) {
		t.Fatal(l)
	}

	fr.set("failed")
	bad := call("POST", "/projects/"+id+"/graphics", `{"template":"bb","frames":20}`, 202)["ref"].(string)
	if s := wait(strings.TrimPrefix(bad, "gfx:"), gfxFailed); !strings.Contains(s["error"].(string), "kaputt") {
		t.Fatal(s)
	}
	call("GET", "/graphics/..%2Fx", "", 422)
	call("DELETE", "/projects/"+id, "", 204)
	if left, _ := os.ReadDir(filepath.Join(dir, "data", "graphics")); len(left) != 0 {
		t.Fatal("Grafiken des gelöschten Projekts bleiben liegen", left)
	}
	m.end()
}
