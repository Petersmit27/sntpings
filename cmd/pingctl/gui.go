package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"image"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"sntping/pinger"
)

const (
	defaultStream = "https://tv.pings.utwente.io/4k60_hls.m3u8"
	canvasW       = 3840
	canvasH       = 2160
)

//go:embed gui.html
var guiPage []byte

type guiImage struct {
	pinger.SceneImage
	W int `json:"w"`
	H int `json:"h"`
}

type guiServer struct {
	stream string
	pusher *livePusher

	mu    sync.Mutex
	scene pinger.Scene

	shotMu sync.Mutex
	shot   []byte
}

func cmdGUI(args []string) error {
	fs := flag.NewFlagSet("gui", flag.ContinueOnError)
	addr := fs.String("addr", "localhost:8484", "address to serve the editor on")
	stream := fs.String("stream", defaultStream, "livestream to take the background screenshot from")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return fmt.Errorf("gui needs ffmpeg to take a screenshot of the livestream")
	}
	s, err := loadScene()
	if err != nil {
		return err
	}
	pusher, err := startPusher()
	if err != nil {
		return err
	}
	defer pusher.close()

	g := &guiServer{stream: *stream, pusher: pusher, scene: s}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(guiPage)
	})
	mux.HandleFunc("GET /api/scene", g.handleScene)
	mux.HandleFunc("POST /api/images", g.handleAdd)
	mux.HandleFunc("POST /api/images/{name}", g.handleUpdate)
	mux.HandleFunc("DELETE /api/images/{name}", g.handleRemove)
	mux.HandleFunc("GET /images/{name}", g.handleImage)
	mux.HandleFunc("GET /snapshot.jpg", g.handleSnapshot)

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	fmt.Printf("editor on http://%s (connected to %d servers); Ctrl-C to quit, the scene keeps running\n", ln.Addr(), len(hosts))
	return http.Serve(ln, mux)
}

func (g *guiServer) handleScene(w http.ResponseWriter, _ *http.Request) {
	g.mu.Lock()
	imgs := make([]guiImage, len(g.scene.Images))
	for i, img := range g.scene.Images {
		p, _ := imageSize(img.Src)
		imgs[i] = guiImage{SceneImage: img, W: p.X, H: p.Y}
	}
	g.mu.Unlock()
	writeJSON(w, map[string]any{"width": canvasW, "height": canvasH, "images": imgs})
}

func (g *guiServer) handleUpdate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		X     *float64 `json:"x"`
		Y     *float64 `json:"y"`
		Scale *float64 `json:"scale"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Scale != nil && *req.Scale <= 0 {
		http.Error(w, "scale must be greater than 0", http.StatusBadRequest)
		return
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	i := g.scene.Find(r.PathValue("name"))
	if i < 0 {
		http.Error(w, "no such image", http.StatusNotFound)
		return
	}
	img := &g.scene.Images[i]
	if req.X != nil {
		img.X = pinger.ClampPct(*req.X)
	}
	if req.Y != nil {
		img.Y = pinger.ClampPct(*req.Y)
	}
	if req.Scale != nil {
		img.Scale = *req.Scale
	}
	g.commit(w, map[string]any{"image": *img})
}

// handleAdd stores an uploaded image next to scene.json, copies it to every
// server and only then adds it on top of the scene, so no pingd sees a scene
// whose file has not arrived yet.
func (g *guiServer) handleAdd(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 256<<20)
	f, hdr, err := r.FormFile("file")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		http.Error(w, hdr.Filename+": not an image I can read: "+err.Error(), http.StatusBadRequest)
		return
	}
	scale := startScale(cfg.Width, cfg.Height)
	tw := max(1, int(math.Round(float64(cfg.Width)*scale)))
	th := max(1, int(math.Round(float64(cfg.Height)*scale)))
	x, y := 50.0, 50.0
	if cx, err := strconv.ParseFloat(r.FormValue("cx"), 64); err == nil {
		x = centredPct(cx, canvasW, tw)
	}
	if cy, err := strconv.ParseFloat(r.FormValue("cy"), 64); err == nil {
		y = centredPct(cy, canvasH, th)
	}
	g.mu.Lock()
	inUse := map[string]string{}
	for _, img := range g.scene.Images {
		inUse[img.File] = img.Src
	}
	g.mu.Unlock()
	abs, err := storeUpload(hdr.Filename, data, inUse)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := uploadFiles(abs); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	base := filepath.Base(abs)
	name := uniqueName(g.scene, strings.TrimSuffix(base, filepath.Ext(base)))
	g.scene.Images = append(g.scene.Images, pinger.SceneImage{
		Name: name, File: base, Src: abs, X: x, Y: y, Scale: scale,
	})
	g.commit(w, map[string]any{"name": name})
}

func (g *guiServer) handleRemove(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	i := g.scene.Find(r.PathValue("name"))
	if i < 0 {
		http.Error(w, "no such image", http.StatusNotFound)
		return
	}
	g.scene.Images = append(g.scene.Images[:i], g.scene.Images[i+1:]...)
	g.commit(w, map[string]any{})
}

// commit saves and pushes the scene and answers with resp plus how many
// servers got it. The caller holds g.mu.
func (g *guiServer) commit(w http.ResponseWriter, resp map[string]any) {
	if err := g.scene.Save(sceneFile); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	resp["servers"], resp["of"] = g.pusher.push(g.scene), len(hosts)
	writeJSON(w, resp)
}

// storeUpload writes an uploaded file into the working directory, reusing a
// file with the same name and contents and otherwise picking a free name.
// The servers keep every image under its base name, so a name the scene
// already uses for another file (inUse maps base name to source) is taken too.
func storeUpload(filename string, data []byte, inUse map[string]string) (string, error) {
	base := filepath.Base(filepath.Clean("/" + filename))
	if base == "/" || base == "." {
		base = "upload"
	}
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	for n := 1; ; n++ {
		name := base
		if n > 1 {
			name = fmt.Sprintf("%s-%d%s", stem, n, ext)
		}
		abs, err := filepath.Abs(name)
		if err != nil {
			return "", err
		}
		if src, ok := inUse[name]; ok && src != abs {
			continue
		}
		existing, err := os.ReadFile(abs)
		if os.IsNotExist(err) {
			return abs, os.WriteFile(abs, data, 0o644)
		}
		if err == nil && bytes.Equal(existing, data) {
			return abs, nil
		}
	}
}

// startScale shrinks a new image to at most half the canvas each way, so a
// big photo does not cover the whole screen before it is placed.
func startScale(w, h int) float64 {
	s := math.Min(1, math.Min(canvasW/2/float64(w), canvasH/2/float64(h)))
	return math.Max(0.01, math.Floor(s*100)/100)
}

// centredPct is the position that centres an image of size on canvas pixel c.
func centredPct(c float64, canvas, size int) float64 {
	if canvas <= size {
		return 0
	}
	return pinger.ClampPct((c - float64(size)/2) * 100 / float64(canvas-size))
}

func (g *guiServer) handleImage(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	i := g.scene.Find(r.PathValue("name"))
	src := ""
	if i >= 0 {
		src = g.scene.Images[i].Src
	}
	g.mu.Unlock()
	if src == "" {
		http.NotFound(w, r)
		return
	}
	http.ServeFile(w, r, src)
}

// handleSnapshot serves the last screenshot of the livestream, taking a new
// one when there is none yet or the page asks for a refresh.
func (g *guiServer) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	g.shotMu.Lock()
	defer g.shotMu.Unlock()
	if g.shot == nil || r.URL.Query().Has("refresh") {
		shot, err := grabFrame(r.Context(), g.stream)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		g.shot = shot
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(g.shot)
}

func grabFrame(ctx context.Context, stream string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, "ffmpeg", "-hide_banner", "-loglevel", "error",
		"-i", stream, "-frames:v", "1", "-f", "image2", "-c:v", "mjpeg", "-q:v", "3", "pipe:1")
	var out, errOut bytes.Buffer
	c.Stdout, c.Stderr = &out, &errOut
	if err := c.Run(); err != nil {
		return nil, fmt.Errorf("screenshot of %s: %v: %s", stream, err, bytes.TrimSpace(errOut.Bytes()))
	}
	return out.Bytes(), nil
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		fmt.Fprintln(os.Stderr, "gui:", err)
	}
}
