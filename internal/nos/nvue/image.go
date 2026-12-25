package nvue

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/nos"
)

// A Cumulus switch's image management, as `nv action … system image` and NVUE's REST API carry it
// (Cumulus Linux 5.14, "Upgrading Cumulus Linux", optimized image upgrade; D89):
//
//	nv action fetch system image <url>              POST system/image             {"@fetch": {"state": "start", "parameters": {"remote-url": <url>}}}
//	nv action install system image files <f> [force] POST system/image/files/<f>  {"@install": {"state": "start", "parameters": {"force": …}}}
//	nv action boot-next system image other [rollback] POST system/image           {"@boot-next": {"state": "start", "parameters": {"partition": "other"}}}
//	nv show system image [files]                    GET system/image, system/image/files
//	nv action reboot system                         POST system {"@reboot": …}: the switch boots its next partition
//
// The switch has two partitions. An install writes the image into the one it is not running;
// boot-next makes that the one it boots; the reboot boots it, with the switch's configuration,
// identity (serial, MACs) and hostname kept ("maintains the current switch configuration").
// Each action answers with its id, and GET action/<id> is its state (action_success,
// action_error, running), as NVUE's actions are polled.
//
// What the documentation leaves open, the twin decides: the REST parameter names (remote-url,
// force, partition: other, partition1, partition2), the files listing's shape ({<file>: {path}}),
// and an image's release, read from its file name (cumulus-linux-<x.y.z>-…) rather than from the
// image's metadata.

// ImageDir is where fetched images are kept on the switch.
const ImageDir = "/var/images"

// ImageStatusFile is where the switch records the release its running partition holds, so the
// switch's /etc/os-release follows an image upgrade (clsys.Release reads it).
const ImageStatusFile = nos.Day0State + "/image/status.json"

var imageRelease = regexp.MustCompile(`cumulus-linux-(\d+\.\d+\.\d+)`)

// partition is one of the switch's two image slots.
type partition struct {
	Release string // "" when empty
	BuildID string
}

// imageFile is a fetched image.
type imageFile struct {
	Release string
	URL     string
}

// images is the switch's image state.
type images struct {
	mu sync.Mutex
	// build is the switch's build the state was made for: an ONIE install of another NOS (which
	// calls SetBuild without BootImage) starts it again
	build   string
	parts   [2]partition
	current int // 0 or 1
	next    int
	files   map[string]imageFile
	actions map[string]*imageAction
	seq     int
}

// imageAction is one action's state, GET action/<id>.
type imageAction struct {
	State  string `json:"state"`
	Status string `json:"status"`
	Detail string `json:"detail"`
	Issue  []any  `json:"issue"`
	HTTP   int    `json:"http_status"`
	Timer  int    `json:"timeout"`
	Type   string `json:"type"`
}

// imagesInit gives the running partition the switch's build, once. Called with im.mu held.
func (s *Server) imagesInit() {
	im := &s.img
	if b := s.build(); im.build != b {
		im.build = b
		v := s.Version().String()
		im.parts, im.current, im.next = [2]partition{{Release: v, BuildID: v + ".0001"}}, 0, 0
	}
	if im.files == nil {
		im.files = map[string]imageFile{}
		im.actions = map[string]*imageAction{}
	}
}

func partitionDoc(p partition, n int) map[string]any {
	disk := fmt.Sprintf("/dev/sda%d", 4+n)
	if p.Release == "" {
		return map[string]any{"disk": disk}
	}
	return map[string]any{"build-id": p.BuildID, "description": "Cumulus Linux " + p.Release, "disk": disk, "release": p.Release}
}

// imageShow is GET system/image (`nv show system image`).
func (s *Server) imageShow() map[string]any {
	im := &s.img
	im.mu.Lock()
	defer im.mu.Unlock()
	s.imagesInit()
	return map[string]any{
		"current":    strconv.Itoa(im.current + 1),
		"next":       strconv.Itoa(im.next + 1),
		"partition1": partitionDoc(im.parts[0], 1),
		"partition2": partitionDoc(im.parts[1], 2),
		"files":      s.imageFilesLocked(),
	}
}

func (s *Server) imageFilesLocked() map[string]any {
	out := map[string]any{}
	for name := range s.img.files {
		out[name] = map[string]any{"path": path.Join(ImageDir, name)}
	}
	return out
}

// imageFiles is GET system/image/files.
func (s *Server) imageFiles() map[string]any {
	s.img.mu.Lock()
	defer s.img.mu.Unlock()
	s.imagesInit()
	return s.imageFilesLocked()
}

// imageAction serves POST on system/image (@fetch, @boot-next) and system/image/files/<f>
// (@install). ok is false when the request is not an image action.
func (s *Server) imageAction(w http.ResponseWriter, r *http.Request, p []string, body map[string]any) bool {
	params := func(verb string) (map[string]any, bool) {
		v, ok := body[verb]
		if !ok {
			return nil, false
		}
		m, _ := v.(map[string]any)
		ps, _ := m["parameters"].(map[string]any)
		if ps == nil {
			ps = map[string]any{}
		}
		return ps, true
	}
	switch {
	case len(p) == 2 && p[0] == "system" && p[1] == "image":
		if ps, ok := params("@fetch"); ok {
			u := firstString(ps, "remote-url", "url", "uri")
			s.startImageAction(w, r, "image-fetch", func(ctx context.Context) (string, error) { return s.fetchImage(ctx, u) })
			return true
		}
		if ps, ok := params("@boot-next"); ok {
			which := firstString(ps, "partition", "image", "next")
			rollback, _ := ps["rollback"].(bool)
			if which == "" {
				which = "other"
			}
			s.startImageAction(w, r, "image-boot-next", func(context.Context) (string, error) { return s.bootNext(which, rollback) })
			return true
		}
	case len(p) == 4 && p[0] == "system" && p[1] == "image" && p[2] == "files":
		if ps, ok := params("@install"); ok {
			force, _ := ps["force"].(bool)
			file := p[3]
			s.startImageAction(w, r, "image-install", func(context.Context) (string, error) { return s.installImage(file, force) })
			return true
		}
	}
	return false
}

func firstString(m map[string]any, names ...string) string {
	for _, n := range names {
		if v, ok := m[n].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

// startImageAction runs an action, answering with its id at once, as NVUE does.
func (s *Server) startImageAction(w http.ResponseWriter, r *http.Request, name string, do func(context.Context) (string, error)) {
	im := &s.img
	im.mu.Lock()
	s.imagesInit()
	im.seq++
	id := strconv.Itoa(im.seq)
	a := &imageAction{State: "running", Status: name + " running", Issue: []any{}, HTTP: http.StatusOK, Timer: 600}
	im.actions[id] = a
	im.mu.Unlock()
	s.emit(r, Event{Op: "action." + name})
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		msg, err := do(ctx)
		im.mu.Lock()
		if err != nil {
			a.State, a.Status, a.Detail, a.HTTP = "action_error", err.Error(), err.Error(), http.StatusBadRequest
			a.Issue = []any{map[string]any{"message": err.Error()}}
		} else {
			a.State, a.Status, a.Detail = "action_success", msg, msg
		}
		im.mu.Unlock()
		if err != nil {
			s.emit(nil, Event{Op: "action." + name, Issue: err.Error()})
		}
	}()
	writeJSON(w, http.StatusOK, json.Number(id))
}

// actionStatus is GET action/<id>.
func (s *Server) actionStatus(w http.ResponseWriter, id string) {
	im := &s.img
	im.mu.Lock()
	s.imagesInit()
	a := im.actions[id]
	var out imageAction
	if a != nil {
		out = *a
	}
	im.mu.Unlock()
	if a == nil {
		problem(w, http.StatusNotFound, "Not Found", "no action "+id)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// fetchImage is @fetch: the switch downloads the image (curl, in the management VRF when it has
// one) into ImageDir. Without a runner (a switch the twin configures) nothing is downloaded and
// the file is recorded.
func (s *Server) fetchImage(ctx context.Context, raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "sftp" && u.Scheme != "scp") || u.Host == "" {
		return "", fmt.Errorf("remote-url %q: an http, https, sftp or scp URL", raw)
	}
	name := path.Base(u.Path)
	m := imageRelease.FindStringSubmatch(name)
	if m == nil {
		return "", fmt.Errorf("%s is not a Cumulus Linux image (cumulus-linux-<release>-<platform>.bin)", name)
	}
	if s.run != nil {
		dst := path.Join(ImageDir, name)
		q := func(x string) string { return "'" + strings.ReplaceAll(x, "'", "") + "'" }
		get := "curl --fail --silent --show-error --insecure --output " + q(dst+".nvfetch") + " " + q(raw)
		script := "mkdir -p " + ImageDir + " && { ip vrf exec mgmt " + get + " 2>/dev/null || " + get + "; } && mv " + q(dst+".nvfetch") + " " + q(dst)
		if out, err := s.run(ctx, "sh", "-c", script); err != nil {
			_, _ = s.run(ctx, "rm", "-f", dst+".nvfetch")
			return "", fmt.Errorf("fetching %s: %v %s", raw, err, strings.TrimSpace(out))
		}
	}
	s.img.mu.Lock()
	s.img.files[name] = imageFile{Release: m[1], URL: raw}
	s.img.mu.Unlock()
	return "Fetched " + name, nil
}

// installImage is @install: the image goes into the partition the switch is not running.
func (s *Server) installImage(file string, force bool) (string, error) {
	im := &s.img
	im.mu.Lock()
	defer im.mu.Unlock()
	f, ok := im.files[file]
	if !ok {
		return "", fmt.Errorf("no image %s in %s: fetch it first", file, ImageDir)
	}
	if _, err := ParseVersion(f.Release); err != nil {
		return "", err
	}
	if f.Release == im.parts[im.current].Release && !force {
		return "", fmt.Errorf("Cumulus Linux %s is the running release: use force to install it again", f.Release)
	}
	other := 1 - im.current
	im.parts[other] = partition{Release: f.Release, BuildID: f.Release + ".0001"}
	return fmt.Sprintf("Installed %s in partition%d; run boot-next other, then reboot", file, other+1), nil
}

// bootNext is @boot-next: the partition the next reboot boots.
func (s *Server) bootNext(which string, rollback bool) (string, error) {
	im := &s.img
	im.mu.Lock()
	defer im.mu.Unlock()
	n := -1
	switch which {
	case "other":
		n = 1 - im.current
	case "partition1", "1":
		n = 0
	case "partition2", "2":
		n = 1
	default:
		return "", fmt.Errorf("boot-next %q: other, partition1 or partition2", which)
	}
	if im.parts[n].Release == "" {
		return "", fmt.Errorf("partition%d holds no image", n+1)
	}
	im.next = n
	msg := fmt.Sprintf("The next boot is partition%d (Cumulus Linux %s)", n+1, im.parts[n].Release)
	if rollback {
		msg += ", rolling back"
	}
	return msg, nil
}

// BootImage is the switch booting: the partition boot-next chose becomes the running one, its
// release the switch's build (its NVUE's grammar and what it reports), the configuration kept.
// The substrate calls it while the switch is down for a reboot. It returns the release booted
// when it changed, else "".
func (s *Server) BootImage(ctx context.Context) string {
	im := &s.img
	im.mu.Lock()
	s.imagesInit()
	if im.next == im.current {
		im.mu.Unlock()
		return ""
	}
	rel := im.parts[im.next].Release
	v, err := ParseVersion(rel)
	if err != nil {
		im.mu.Unlock()
		return ""
	}
	im.current = im.next
	part := "partition" + strconv.Itoa(im.current+1)
	s.SetBuild(Build(v))
	im.build = s.build()
	im.mu.Unlock()
	if s.run != nil {
		b, _ := json.Marshal(map[string]string{"version": rel, "partition": part})
		_, _ = s.run(ctx, "sh", "-c", `mkdir -p "$(dirname "$1")" && printf '%s' "$2" > "$1"`, "sh", ImageStatusFile, string(b))
	}
	s.emit(nil, Event{Op: "image.boot", State: rel})
	return rel
}
