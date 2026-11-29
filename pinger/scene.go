package pinger

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
)

// Scene is the set of images a pingd server keeps on the canvas. Images are
// drawn in order, so later ones cover earlier ones where they overlap.
// Hosts lists the servers by hostname; each sends only its share of the
// pixels, so together they cover the scene once instead of each sending it
// all. Weights, when set, size each host's share to its relative speed, so
// every pixel is refreshed about as often whichever host sends it.
type Scene struct {
	Images  []SceneImage       `json:"images"`
	Hosts   []string           `json:"hosts,omitempty"`
	Weights map[string]float64 `json:"weights,omitempty"`
}

// SceneImage places one image file. X and Y are percentages of the free
// space (0 = left/top edge, 100 = right/bottom edge), like -x 50% -y 50%.
// Animated GIFs play, with the frame picked from the wall clock.
type SceneImage struct {
	Name    string  `json:"name"`
	File    string  `json:"file"`
	Src     string  `json:"src,omitempty"`
	X       float64 `json:"x"`
	Y       float64 `json:"y"`
	Scale   float64 `json:"scale"`
	Nearest bool    `json:"nearest,omitempty"`
	FrameMs int     `json:"frame_ms,omitempty"` // animated GIFs: show every frame this long instead of the GIF's own timing
	Speed   float64 `json:"speed,omitempty"`    // animated GIFs: playback speed, 0.5 = half speed; 0 means 1
}

// LoadScene reads a scene file; a missing file is an empty scene.
func LoadScene(path string) (Scene, error) {
	var s Scene
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return s, fmt.Errorf("%s: %w", path, err)
	}
	return s, nil
}

// Save writes the scene atomically, so a reader never sees half a file.
func (s Scene) Save(path string) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".scene-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Share is the part of the canvas one host sends.
type Share struct {
	Index, Total int
	// lo and hi bound the pixel hashes this host owns when the scene is
	// weighted; hi == 0 means unweighted, owning hashes where h%Total == Index.
	lo, hi uint64
}

// Share returns this host's share of the pixels. A host that is not listed,
// or a scene without hosts, gets the whole scene. A host without a positive
// weight in a weighted scene counts as an average one.
func (s Scene) Share(hostname string) (sh Share, listed bool) {
	i := slices.Index(s.Hosts, hostname)
	if i < 0 {
		return Share{Index: 0, Total: 1}, len(s.Hosts) == 0
	}
	sh = Share{Index: i, Total: len(s.Hosts)}
	if len(s.Weights) == 0 || sh.Total == 1 {
		return sh, true
	}
	w := make([]float64, sh.Total)
	var sum float64
	var n int
	for k, h := range s.Hosts {
		if v := s.Weights[h]; v > 0 {
			w[k] = v
			sum += v
			n++
		}
	}
	if n == 0 {
		return sh, true
	}
	avg := sum / float64(n)
	for k := range w {
		if w[k] == 0 {
			w[k] = avg
			sum += avg
		}
	}
	var before float64
	for _, v := range w[:i] {
		before += v
	}
	sh.lo = uint64(before / sum * (1 << 32))
	sh.hi = uint64((before + w[i]) / sum * (1 << 32))
	if i == sh.Total-1 {
		sh.hi = 1 << 32
	}
	return sh, true
}

// Fraction is the part of the canvas this share covers.
func (sh Share) Fraction() float64 {
	if sh.hi == 0 {
		return 1 / float64(max(1, sh.Total))
	}
	return float64(sh.hi-sh.lo) / (1 << 32)
}

// Owns reports whether canvas pixel (x, y) is in this share. The hash
// scatters neighbouring pixels across servers, and depends only on the
// position, so a pixel stays with the same server when its colour changes.
func (sh Share) Owns(x, y int) bool {
	if sh.Total <= 1 {
		return true
	}
	h := pixelHash(x, y)
	if sh.hi == 0 {
		return int(h%uint32(sh.Total)) == sh.Index
	}
	return uint64(h) >= sh.lo && uint64(h) < sh.hi
}

func (sh Share) String() string {
	if sh.hi == 0 {
		return fmt.Sprintf("%d/%d", sh.Index+1, sh.Total)
	}
	return fmt.Sprintf("%d/%d weighted %.2f%%", sh.Index+1, sh.Total, 100*sh.Fraction())
}

func pixelHash(x, y int) uint32 {
	h := uint32(x)*0x9E3779B1 ^ uint32(y)*0x85EBCA77
	h ^= h >> 15
	h *= 0x2C1B3C6D
	h ^= h >> 12
	return h
}

// Find returns the index of the image called name, or -1.
func (s Scene) Find(name string) int {
	for i, img := range s.Images {
		if img.Name == name {
			return i
		}
	}
	return -1
}

// StepScale returns the next scale up (dir > 0) or down (dir < 0) on the
// same grid the -live keys use.
func StepScale(s float64, dir int) float64 {
	return stepScale(s, dir)
}

// SpeedSteps are the playback speeds pingctl edit steps through.
var SpeedSteps = []float64{0.05, 0.1, 0.2, 0.25, 0.33, 0.5, 0.75, 1, 1.25, 1.5, 2, 3, 4}

// StepSpeed returns the next playback speed up (dir > 0) or down (dir < 0).
func StepSpeed(speed float64, dir int) float64 {
	if speed <= 0 {
		speed = 1
	}
	if dir > 0 {
		for _, v := range SpeedSteps {
			if v > speed+1e-9 {
				return v
			}
		}
		return SpeedSteps[len(SpeedSteps)-1]
	}
	for i := len(SpeedSteps) - 1; i >= 0; i-- {
		if SpeedSteps[i] < speed-1e-9 {
			return SpeedSteps[i]
		}
	}
	return SpeedSteps[0]
}

// ClampPct limits a position to 0-100% in 0.1% steps.
func ClampPct(v float64) float64 {
	return clampPct(v)
}
