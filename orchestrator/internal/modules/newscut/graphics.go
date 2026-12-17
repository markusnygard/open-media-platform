package newscut

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/infantilo/openmediaplatform/orchestrator/internal/modules/review"
	"github.com/infantilo/openmediaplatform/orchestrator/internal/tracing"
)

// Grafik auf der Zeitleiste: OGraf-Vorlagen werden von einem eigenständigen Renderdienst (eigener Container, HTTP-API) zu
// einer Videodatei mit Alphakanal gerendert und wie ein Voice-over im Datenverzeichnis des Moduls abgelegt (Verweis
// „gfx:<id>“). Vorlage und Daten bleiben gespeichert, damit sich eine Grafik später ändern lässt. Fremder Vorlagen-Code
// läuft nur im Renderdienst, nie im Orchestrator.

const (
	maxGraphicData  = 256 << 10
	maxGraphicList  = 32 << 20
	maxGraphicBytes = int64(8) << 30
	// maxGraphicSeconds: längste Grafik (der Dienst selbst begrenzt zusätzlich).
	maxGraphicSeconds = 600
	graphicTimeout    = time.Hour
)

const (
	gfxRendering = "rendering"
	gfxReady     = "ready"
	gfxFailed    = "failed"
)

var (
	errGraphicsOff = errors.New("Grafik-Renderer nicht eingerichtet (OMP_NEWSCUT_GRAPHICS_URL)")
	errGraphics    = errors.New("Grafik-Renderer")
)

// Graphic beschreibt eine Grafik: was gerendert wurde und der Stand.
type Graphic struct {
	Template string                     `json:"template"`
	Name     string                     `json:"name"`
	Data     map[string]json.RawMessage `json:"data"`
	State    string                     `json:"state"`
	Error    string                     `json:"error,omitempty"`
}

// graphicMeta ist die abgelegte Beschreibung (<id>.json neben <id>.mov).
type graphicMeta struct {
	Graphic
	Project  string      `json:"project"`
	Format   string      `json:"format"`
	Frames   int64       `json:"frames"`
	Rate     review.Rate `json:"rate"`
	RenderID string      `json:"renderId"`
	Created  time.Time   `json:"created"`
}

// GraphicTemplate ist eine wählbare Vorlage des Renderdienstes.
type GraphicTemplate struct {
	Ref     string          `json:"ref"`
	Name    string          `json:"name"`
	Formats []string        `json:"formats"`
	Schema  json.RawMessage `json:"schema,omitempty"`
}

type graphicsStore struct {
	ctx   context.Context // Lebensdauer des Moduls (Abholen im Hintergrund)
	dir   string
	base  string // Adresse des Renderdienstes ohne Schrägstrich am Ende; leer = aus
	token string
	http  *http.Client
	poll  time.Duration

	mu     sync.Mutex
	active map[string]bool // Grafiken, deren Ergebnis gerade abgeholt wird
}

func newGraphicsStore(ctx context.Context, dir, base, token string) *graphicsStore {
	return &graphicsStore{ctx: ctx, dir: dir, base: strings.TrimRight(base, "/"), token: token, poll: time.Second, active: map[string]bool{},
		http: &http.Client{
			// Weiterleitungen nie folgen: das Token geht nur an die eingerichtete Adresse.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}}
}

// graphicsConfig liest Adresse und Token aus der Umgebung (Token bevorzugt aus einer Datei).
func graphicsConfig() (base, token string) {
	base = strings.TrimSpace(os.Getenv("OMP_NEWSCUT_GRAPHICS_URL"))
	if base == "" {
		return "", ""
	}
	if u, err := url.Parse(base); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		slog.Warn("newscut: OMP_NEWSCUT_GRAPHICS_URL ungültig, Grafik bleibt aus")
		return "", ""
	}
	token = os.Getenv("OMP_NEWSCUT_GRAPHICS_TOKEN")
	if path := os.Getenv("OMP_NEWSCUT_GRAPHICS_TOKEN_FILE"); path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			slog.Warn("newscut: Token-Datei des Grafik-Renderers nicht lesbar", "error", err)
		} else {
			token = string(b)
		}
	}
	return base, strings.TrimSpace(token)
}

// graphicFormat wählt das Ausgabeformat des Renderdienstes. Andere Größen im gleichen Seitenverhältnis werden beim
// Einblenden skaliert.
func graphicFormat(rate review.Rate, width, height int) (string, error) {
	fps := ""
	switch {
	case sameRate(rate, review.Rate{Num: 25, Den: 1}):
		fps = "p25"
	case sameRate(rate, review.Rate{Num: 50, Den: 1}):
		fps = "p50"
	default:
		return "", fmt.Errorf("%w: Grafik gibt es nur für Projekte mit 25 oder 50 Bildern/s", ErrValidation)
	}
	switch {
	case width*9 == height*16 && height > 1080:
		return "2160" + fps, nil
	case width*9 == height*16:
		return "1080" + fps, nil
	case width*16 == height*9:
		return "1080x1920" + fps, nil
	case width == height:
		return "1080x1080" + fps, nil
	}
	return "", fmt.Errorf("%w: Grafik gibt es nur für 16:9, 9:16 und 1:1", ErrValidation)
}

func (g *graphicsStore) enabled() bool { return g.base != "" }

// request ruft den Renderdienst auf; der Aufrufer schließt den Körper.
func (g *graphicsStore) request(ctx context.Context, method, path string, body any) (*http.Response, error) {
	if !g.enabled() {
		return nil, errGraphicsOff
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, g.base+path, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if g.token != "" {
		req.Header.Set("Authorization", "Bearer "+g.token)
	}
	res, err := g.http.Do(req)
	if err != nil {
		slog.Warn("newscut: Grafik-Renderer nicht erreichbar", "error", err)
		return nil, fmt.Errorf("%w nicht erreichbar", errGraphics)
	}
	if res.StatusCode/100 != 2 {
		defer res.Body.Close()
		var e struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&e)
		return nil, &graphicsStatus{code: res.StatusCode, msg: e.Error}
	}
	return res, nil
}

// graphicsStatus: ablehnende Antwort des Renderdienstes.
type graphicsStatus struct {
	code int
	msg  string
}

func (e *graphicsStatus) Error() string {
	if e.msg == "" {
		return fmt.Sprintf("%v: HTTP %d", errGraphics, e.code)
	}
	return fmt.Sprintf("%v: %s", errGraphics, e.msg)
}

func (*graphicsStatus) Unwrap() error { return errGraphics }

func (g *graphicsStore) call(ctx context.Context, method, path string, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	res, err := g.request(ctx, method, path, body)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if err := json.NewDecoder(io.LimitReader(res.Body, maxGraphicList)).Decode(out); err != nil {
		return fmt.Errorf("%w: Antwort nicht lesbar", errGraphics)
	}
	return nil
}

// Templates: Vorlagen des Renderdienstes, die es im Format des Projekts gibt.
func (g *graphicsStore) Templates(ctx context.Context, format string) ([]GraphicTemplate, error) {
	var all []GraphicTemplate
	if err := g.call(ctx, http.MethodGet, "/api/graphics", nil, &all); err != nil {
		return nil, err
	}
	out := []GraphicTemplate{}
	for _, t := range all {
		for _, f := range t.Formats {
			if f == format {
				out = append(out, t)
				break
			}
		}
	}
	return out, nil
}

// withDefaults ergänzt fehlende Felder aus den Vorgaben des Vorlagen-Schemas (auch in verschachtelten Objekten). Der
// Renderdienst nimmt Daten unverändert; ohne Ergänzung fehlten z. B. die Farben, wenn nur die Texte angegeben sind.
func withDefaults(schema json.RawMessage, data map[string]json.RawMessage) map[string]json.RawMessage {
	var s struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	_ = json.Unmarshal(schema, &s)
	out := map[string]json.RawMessage{}
	for k, v := range data {
		out[k] = v
	}
	for k, raw := range s.Properties {
		var p struct {
			Default    json.RawMessage            `json:"default"`
			Properties map[string]json.RawMessage `json:"properties"`
		}
		if json.Unmarshal(raw, &p) != nil {
			continue
		}
		v, given := out[k]
		if !given && len(p.Default) > 0 {
			v, given = p.Default, true
			out[k] = v
		}
		if len(p.Properties) == 0 {
			continue
		}
		var sub map[string]json.RawMessage
		if given && (json.Unmarshal(v, &sub) != nil || sub == nil) {
			continue // kein Objekt angegeben: so lassen
		}
		if merged := withDefaults(raw, sub); len(merged) > 0 {
			if b, err := json.Marshal(merged); err == nil {
				out[k] = b
			}
		}
	}
	return out
}

// prepare sucht die Vorlage im Format des Projekts und ergänzt die Daten um die Vorgaben.
func (g *graphicsStore) prepare(ctx context.Context, p Project, template string, data map[string]json.RawMessage) (GraphicTemplate, string, map[string]json.RawMessage, error) {
	format, err := graphicFormat(p.Rate, p.Width, p.Height)
	if err != nil {
		return GraphicTemplate{}, "", nil, err
	}
	list, err := g.Templates(ctx, format)
	if err != nil {
		return GraphicTemplate{}, "", nil, err
	}
	for _, t := range list {
		if t.Ref != template {
			continue
		}
		data = withDefaults(t.Schema, data)
		if b, err := json.Marshal(data); err != nil || len(b) > maxGraphicData {
			return t, "", nil, fmt.Errorf("%w: Grafikdaten ungültig oder zu groß", ErrValidation)
		}
		return t, format, data, nil
	}
	return GraphicTemplate{}, "", nil, fmt.Errorf("%w: Vorlage unbekannt oder nicht im Format %s verfügbar", ErrValidation, format)
}

// badRequest macht aus einer inhaltlichen Ablehnung des Renderdienstes einen Eingabefehler.
func badRequest(err error) error {
	var st *graphicsStatus
	if errors.As(err, &st) && st.code == http.StatusBadRequest {
		return fmt.Errorf("%w: %s", ErrValidation, st.msg)
	}
	return err
}

// Preview liefert ein Standbild (PNG mit Alphakanal) der Grafik, ohne sie anzulegen.
func (g *graphicsStore) Preview(ctx context.Context, p Project, template string, data map[string]json.RawMessage) ([]byte, error) {
	_, format, data, err := g.prepare(ctx, p, template, data)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, err := g.request(ctx, http.MethodPost, "/api/preview", map[string]any{"graphic": template, "format": format, "data": data})
	if err != nil {
		return nil, badRequest(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, maxGraphicList+1))
	if err != nil || len(b) > maxGraphicList || !bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")) {
		return nil, fmt.Errorf("%w: Standbild nicht lesbar", errGraphics)
	}
	return b, nil
}

// Add gibt eine Grafik in Auftrag und liefert sofort den Quellverweis (Stand „rendering“).
func (g *graphicsStore) Add(ctx context.Context, p Project, template string, data map[string]json.RawMessage, frames int64) (Source, error) {
	if frames < 1 || frames*p.Rate.Den > maxGraphicSeconds*p.Rate.Num {
		return Source{}, fmt.Errorf("%w: Grafik muss 1 Bild bis %d Sekunden lang sein", ErrValidation, maxGraphicSeconds)
	}
	tpl, format, data, err := g.prepare(ctx, p, template, data)
	if err != nil {
		return Source{}, err
	}
	if err := os.MkdirAll(g.dir, 0o755); err != nil {
		return Source{}, err
	}
	var job struct {
		ID string `json:"id"`
	}
	err = g.call(ctx, http.MethodPost, "/api/renders", map[string]any{
		"graphic": template, "format": format, "durationFrames": frames, "data": data, "schedule": "auto", "encodes": []string{"prores"}}, &job)
	if err != nil {
		return Source{}, badRequest(err)
	}
	if !validRenderID(job.ID) {
		return Source{}, fmt.Errorf("%w: Auftragskennung ungültig", errGraphics)
	}
	id := tracing.NewID()
	m := graphicMeta{Graphic: Graphic{Template: template, Name: tpl.Name, Data: data, State: gfxRendering}, Project: p.ID,
		Format: format, Frames: frames, Rate: p.Rate, RenderID: job.ID, Created: time.Now().UTC()}
	if err := g.write(id, m); err != nil {
		return Source{}, err
	}
	return g.Resolve("gfx:" + id)
}

func validRenderID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if (c < '0' || c > '9') && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

func (g *graphicsStore) file(id, ext string) string { return filepath.Join(g.dir, id+ext) }

func (g *graphicsStore) read(id string) (graphicMeta, error) {
	var m graphicMeta
	b, err := os.ReadFile(g.file(id, ".json"))
	if err != nil {
		return m, ErrNotFound
	}
	return m, json.Unmarshal(b, &m)
}

// write ersetzt die Beschreibung in einem Zug (Leser sehen nie eine halbe Datei).
func (g *graphicsStore) write(id string, m graphicMeta) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	tmp := g.file(id, ".json.part")
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, g.file(id, ".json"))
}

// Resolve liefert die Grafik als Quelle. Ein noch laufender Auftrag wird dabei (auch nach einem Neustart) weiterverfolgt.
func (g *graphicsStore) Resolve(ref string) (Source, error) {
	id := strings.TrimPrefix(ref, "gfx:")
	if !validVoiceID(id) {
		return Source{}, fmt.Errorf("%w: unbekannte Grafik", ErrValidation)
	}
	m, err := g.read(id)
	if err != nil {
		return Source{}, err
	}
	if m.State == gfxRendering {
		g.follow(id, m)
	}
	path, err := filepath.Abs(g.file(id, ".mov"))
	if err != nil {
		return Source{}, err
	}
	gr := m.Graphic
	return Source{Ref: ref, Title: graphicTitle(gr), Frames: m.Frames, Rate: m.Rate, HasVideo: true, Path: path, Rev: id, Graphic: &gr}, nil
}

// graphicTitle: erst der Text (fester Feldvorrang), dann die Vorlage — auf schmalen Clips der Zeitleiste ist nur der Anfang lesbar.
func graphicTitle(g Graphic) string {
	for _, k := range []string{"name", "title", "headline", "text"} {
		var s string
		if json.Unmarshal(g.Data[k], &s) == nil && strings.TrimSpace(s) != "" {
			if r := []rune(strings.TrimSpace(s)); len(r) > 60 {
				s = string(r[:60]) + "…"
			}
			return strings.TrimSpace(s) + " · " + g.Name
		}
	}
	return g.Name
}

// follow holt das Ergebnis im Hintergrund ab (je Grafik höchstens ein Lauf).
func (g *graphicsStore) follow(id string, m graphicMeta) {
	if !g.enabled() {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active[id] || g.ctx.Err() != nil {
		return
	}
	g.active[id] = true
	go func() {
		defer func() {
			g.mu.Lock()
			delete(g.active, id)
			g.mu.Unlock()
		}()
		// Der Stand kann sich zwischen Lesen und Start geändert haben.
		if cur, err := g.read(id); err != nil || cur.State != gfxRendering {
			return
		}
		err := g.fetch(id, m)
		if g.ctx.Err() != nil {
			return // Modul endet: nach dem Neustart geht es weiter
		}
		m.State, m.Error = gfxReady, ""
		if err != nil {
			slog.Warn("newscut: Grafik nicht gerendert", "id", id, "error", err)
			m.State, m.Error = gfxFailed, err.Error()
		}
		if _, err := g.read(id); err != nil {
			_ = os.Remove(g.file(id, ".mov")) // inzwischen gelöscht
			return
		}
		if err := g.write(id, m); err != nil {
			slog.Warn("newscut: Grafik-Stand nicht gespeichert", "id", id, "error", err)
		}
	}()
}

// fetch wartet auf das Ende des Renderns und lädt die Datei. Kurze Ausfälle des Dienstes werden überbrückt.
func (g *graphicsStore) fetch(id string, m graphicMeta) error {
	deadline := m.Created.Add(graphicTimeout)
	t := time.NewTicker(g.poll)
	defer t.Stop()
	for {
		var st struct {
			State string `json:"state"`
			Error string `json:"error"`
		}
		err := g.call(g.ctx, http.MethodGet, "/api/renders/"+m.RenderID, nil, &st)
		var rejected *graphicsStatus
		switch {
		case errors.As(err, &rejected) && rejected.code == http.StatusNotFound:
			return fmt.Errorf("%w: Auftrag nicht mehr vorhanden", errGraphics)
		case err == nil && st.State == "done":
			return g.download(id, m)
		case err == nil && (st.State == "failed" || st.State == "cancelled"):
			if st.Error == "" {
				st.Error = st.State
			}
			return fmt.Errorf("%w: %s", errGraphics, st.Error)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%w: Zeitlimit überschritten", errGraphics)
		}
		select {
		case <-g.ctx.Done():
			return g.ctx.Err()
		case <-t.C:
		}
	}
}

func (g *graphicsStore) download(id string, m graphicMeta) error {
	ctx, cancel := context.WithTimeout(g.ctx, graphicTimeout)
	defer cancel()
	res, err := g.request(ctx, http.MethodGet, "/api/renders/"+m.RenderID+"/files/graphic.mov", nil)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	part := g.file(id, ".mov.part")
	defer os.Remove(part)
	f, err := os.Create(part)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, io.LimitReader(res.Body, maxGraphicBytes+1))
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return fmt.Errorf("%w: Datei nicht vollständig geladen", errGraphics)
	}
	if n == 0 || n > maxGraphicBytes || (res.ContentLength >= 0 && n != res.ContentLength) {
		return fmt.Errorf("%w: Datei leer, unvollständig oder zu groß", errGraphics)
	}
	return os.Rename(part, g.file(id, ".mov"))
}

// RemoveProject löscht alle Grafiken eines gelöschten Projekts.
func (g *graphicsStore) RemoveProject(project string) {
	files, _ := filepath.Glob(filepath.Join(g.dir, "*.json"))
	for _, f := range files {
		id := strings.TrimSuffix(filepath.Base(f), ".json")
		if m, err := g.read(id); err == nil && m.Project == project {
			_ = os.Remove(f)
			_ = os.Remove(g.file(id, ".mov"))
		}
	}
}

// graphicProblems: Gründe, warum eine Zeitleiste mit diesen Quellen noch nicht ausgegeben werden kann.
func graphicProblems(sources map[string]Source) []string {
	var p []string
	for _, s := range sources {
		if s.Graphic == nil {
			continue
		}
		switch s.Graphic.State {
		case gfxRendering:
			p = append(p, fmt.Sprintf("Grafik „%s“ wird noch gerendert", s.Title))
		case gfxFailed:
			p = append(p, fmt.Sprintf("Grafik „%s“ ist fehlgeschlagen: %s", s.Title, s.Graphic.Error))
		}
	}
	return p
}
