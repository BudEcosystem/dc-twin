package nos

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Docker is a NOS runtime on a Docker Engine, spoken to over its unix socket (the Engine API,
// no CLI): the twin creates one container per real switch with no network, and moves the
// switch's ports into the container's network namespace itself, as containerlab does. Opening
// that namespace (/proc/<pid>/ns/net) needs the twin to see the container's process: it runs on
// the Docker host, or in a container sharing its PID namespace. Podman's Docker-compatible API
// (`podman system service`, rootful) serves as well; Podman is recorded where the two differ.
type Docker struct {
	Socket string
	// Podman: the socket is Podman's Docker-compatible API.
	Podman bool
	// Memory, when not 0, is every container's memory limit in bytes, with no swap beyond it
	// (spec.adapters.network.nos.memory): a twin on a shared host bounds what its switches take.
	Memory int64
	c      *http.Client
}

// minMemory is the smallest limit an Engine accepts (Docker's, 6 MiB).
const minMemory = 6 << 20

// ParseMemory reads a container memory limit as the Engine's CLI writes one: bytes, or a number
// with k, m or g (binary units); "" is no limit.
func ParseMemory(s string) (int64, error) {
	if s == "" {
		return 0, nil
	}
	mult := int64(1)
	num := s
	switch strings.ToLower(s[len(s)-1:]) {
	case "k":
		mult, num = 1<<10, s[:len(s)-1]
	case "m":
		mult, num = 1<<20, s[:len(s)-1]
	case "g":
		mult, num = 1<<30, s[:len(s)-1]
	}
	n, err := strconv.ParseInt(num, 10, 64)
	if err != nil || n <= 0 || n > (1<<62)/mult {
		return 0, fmt.Errorf("memory %q: bytes, or a positive number with k, m or g", s)
	}
	if n*mult < minMemory {
		return 0, fmt.Errorf("memory %q: below the 6m an Engine accepts", s)
	}
	return n * mult, nil
}

// Container is a started switch container.
type Container struct {
	ID, Name string
	Pid      int
}

// EngineSocket is the Engine's unix socket: DOCKER_HOST's, or /var/run/docker.sock.
func EngineSocket() (string, error) {
	h := os.Getenv("DOCKER_HOST")
	if h == "" {
		return "/var/run/docker.sock", nil
	}
	if !strings.HasPrefix(h, "unix://") {
		return "", fmt.Errorf("DOCKER_HOST %s: only a unix socket is supported", h)
	}
	return strings.TrimPrefix(h, "unix://"), nil
}

// NewDocker returns a runtime on DOCKER_HOST (unix only) or /var/run/docker.sock, and checks it
// answers.
func NewDocker() (*Docker, error) {
	sock, err := EngineSocket()
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(sock); err != nil {
		return nil, fmt.Errorf("no Docker Engine socket at %s: %w", sock, err)
	}
	d := &Docker{Socket: sock, c: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dd net.Dialer
			return dd.DialContext(ctx, "unix", sock)
		}}}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := d.call(ctx, "GET", "/_ping", nil, nil); err != nil {
		d.Close()
		return nil, fmt.Errorf("the Docker Engine at %s does not answer: %w", sock, err)
	}
	var v struct{ Components []struct{ Name string } }
	if _, err := d.call(ctx, "GET", "/version", nil, &v); err == nil {
		for _, c := range v.Components {
			d.Podman = d.Podman || strings.Contains(c.Name, "Podman")
		}
	}
	return d, nil
}

// Close closes the connections to the Engine kept open between calls. Nothing else does: the Engine
// never times one out, and each holds two goroutines. d still serves calls after it.
func (d *Docker) Close() { d.c.CloseIdleConnections() }

func (d *Docker) call(ctx context.Context, method, path string, body, out any) ([]byte, error) {
	return d.callWith(ctx, method, path, nil, body, out)
}

// callWith is call with more request headers.
func (d *Docker) callWith(ctx context.Context, method, path string, hdr http.Header, body, out any) ([]byte, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://docker"+path, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	resp, err := d.c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		var m struct{ Message string }
		_ = json.Unmarshal(b, &m)
		if m.Message == "" {
			m.Message = strings.TrimSpace(string(b))
		}
		return b, &APIError{Status: resp.StatusCode, Message: m.Message}
	}
	if out != nil && len(b) > 0 {
		if err := json.Unmarshal(b, out); err != nil {
			return b, err
		}
	}
	return b, nil
}

// APIError is an Engine API refusal.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string { return fmt.Sprintf("docker: %d %s", e.Status, e.Message) }

// HasImage reports whether an image is present locally.
func (d *Docker) HasImage(ctx context.Context, image string) bool {
	_, err := d.call(ctx, "GET", "/images/"+url.PathEscape(image)+"/json", nil, nil)
	return err == nil
}

// Spec is what a switch container (or its relay container) is created with.
type Spec struct {
	Name, Image, Hostname string
	Entrypoint, Cmd       []string
	Env                   []string
	Labels                map[string]string
	Sysctls               map[string]string
	// Platform asks for the image's platform (linux/amd64), which an emulated image needs.
	Platform string
	// Privileged runs it privileged (SONiC-VS); otherwise it gets the capabilities a switch needs.
	Privileged bool
	// NetworkMode is "none" (the default: the twin wires it), "container:<id>", sharing a
	// switch's network namespace and its hostname, or a network CreateNetwork made.
	NetworkMode string
	// Binds mounts volumes ("<volume>:<path>[:ro]").
	Binds []string
	// Tmpfs mounts tmpfs file systems, by path.
	Tmpfs map[string]string
	// CapAdd replaces the capabilities a non-privileged switch container gets.
	CapAdd []string
	// Memory, when not 0, is this container's memory limit in bytes in place of the Engine's
	// (a tool beside the switches, such as a NetBox, needs more than a switch).
	Memory int64
}

// switchCaps are what a switch container needs when it is not privileged: it configures its own
// interfaces, bridges and routes, and its relay reads raw frames.
var switchCaps = []string{"NET_ADMIN", "NET_RAW", "NET_BIND_SERVICE", "SYS_ADMIN"}

// Run creates and starts a container (with no network unless it joins a switch's), removing any
// leftover of the same name first.
func (d *Docker) Run(ctx context.Context, s Spec) (*Container, error) {
	// Init: the engine's init (Docker's tini, Podman's catatonit) is PID 1 and reaps every orphan.
	// A switch's start script ends in exec sleep, and FRR's daemons daemonise to PID 1: without a
	// reaper a daemon that exits stays a zombie, which frrinit.sh's stop takes for running (kill
	// -0) until it times out, and its start then fails, as an AS change's restart did (T34)
	hc := map[string]any{"NetworkMode": "none", "Sysctls": s.Sysctls, "Binds": s.Binds, "Tmpfs": s.Tmpfs, "Init": true}
	if s.NetworkMode != "" {
		hc["NetworkMode"] = s.NetworkMode
		if strings.HasPrefix(s.NetworkMode, "container:") && d.Podman {
			// Docker gives a container in another's network namespace that container's hostname;
			// Podman does only when it joins its UTS namespace too, and a relay's circuit id
			// carries the hostname (SONiC's %h)
			hc["UTSMode"] = s.NetworkMode
		}
	}
	mem := d.Memory
	if s.Memory > 0 {
		mem = s.Memory
	}
	if mem > 0 {
		hc["Memory"], hc["MemorySwap"] = mem, mem
	}
	if s.Privileged {
		hc["Privileged"] = true
	} else if s.CapAdd != nil {
		hc["CapAdd"] = s.CapAdd
	} else {
		hc["CapAdd"] = switchCaps
	}
	body := map[string]any{"Image": s.Image, "Cmd": s.Cmd, "Env": s.Env, "Labels": s.Labels, "HostConfig": hc}
	if s.Entrypoint != nil {
		body["Entrypoint"] = s.Entrypoint
	}
	if !strings.HasPrefix(s.NetworkMode, "container:") {
		body["Hostname"] = s.Hostname // a container in another's namespace has its hostname
	}
	id, err := d.create(ctx, s.Name, s.Platform, body)
	if err != nil {
		return nil, fmt.Errorf("create %s from %s: %w", s.Name, s.Image, err)
	}
	if _, err := d.call(ctx, "POST", "/containers/"+id+"/start", nil, nil); err != nil {
		_ = d.Remove(ctx, id)
		return nil, fmt.Errorf("start %s: %w", s.Name, err)
	}
	c := &Container{ID: id, Name: s.Name}
	pid, err := d.Pid(ctx, c.ID)
	if err != nil {
		_ = d.Remove(ctx, id)
		return nil, err
	}
	c.Pid = pid
	return c, nil
}

// CanRun checks that the Docker host runs an image of a foreign platform: it runs /bin/true from
// the image, in a container of the name given, and wants it to exit 0. An aarch64 host without
// binfmt_misc for amd64 fails here, with exec format error, rather than in a switch that never
// boots.
func (d *Docker) CanRun(ctx context.Context, name, image, platform string) error {
	body := map[string]any{"Image": image, "Entrypoint": []string{"/bin/true"}, "Cmd": []string{}, "HostConfig": map[string]any{"NetworkMode": "none"}}
	id, err := d.create(ctx, name, platform, body)
	if err != nil {
		return err
	}
	defer d.Remove(context.Background(), id)
	if _, err := d.call(ctx, "POST", "/containers/"+id+"/start", nil, nil); err != nil {
		return err
	}
	return d.exited(ctx, id)
}

// exited waits for a container to stop and returns an error unless it exited 0, with its output.
func (d *Docker) exited(ctx context.Context, id string) error {
	var res struct{ StatusCode int }
	if _, err := d.call(ctx, "POST", "/containers/"+url.PathEscape(id)+"/wait?condition=not-running", nil, &res); err != nil {
		return err
	}
	if res.StatusCode != 0 {
		logs, _ := d.Logs(ctx, id)
		return fmt.Errorf("exit %d: %s", res.StatusCode, strings.TrimSpace(logs))
	}
	return nil
}

// CreateNetwork creates a bridge network whose containers find each other by name (Podman's and
// Docker's embedded DNS), labelled; one left over by that name is removed first. A container joins
// it by naming it as its Spec.NetworkMode.
func (d *Docker) CreateNetwork(ctx context.Context, name string, labels map[string]string) error {
	_ = d.RemoveNetwork(ctx, name)
	_, err := d.call(ctx, "POST", "/networks/create", map[string]any{"Name": name, "Driver": "bridge", "Labels": labels}, nil)
	return err
}

// RemoveNetwork removes a network; a missing one is not an error.
func (d *Docker) RemoveNetwork(ctx context.Context, name string) error {
	_, err := d.call(ctx, "DELETE", "/networks/"+url.PathEscape(name), nil, nil)
	if ae, ok := err.(*APIError); ok && ae.Status == http.StatusNotFound {
		return nil
	}
	return err
}

// CreateVolume creates a named volume, labelled (so a crashed run's are found by label); one left
// over by that name is removed first.
func (d *Docker) CreateVolume(ctx context.Context, name string, labels map[string]string) error {
	_ = d.RemoveVolume(ctx, name)
	_, err := d.call(ctx, "POST", "/volumes/create", map[string]any{"Name": name, "Labels": labels}, nil)
	return err
}

// RemoveVolume removes a named volume; a missing one is not an error.
func (d *Docker) RemoveVolume(ctx context.Context, name string) error {
	_, err := d.call(ctx, "DELETE", "/volumes/"+url.PathEscape(name)+"?force=1", nil, nil)
	if ae, ok := err.(*APIError); ok && ae.Status == http.StatusNotFound {
		return nil
	}
	return err
}

// Pid is a running container's init process id.
func (d *Docker) Pid(ctx context.Context, id string) (int, error) {
	var info struct {
		State struct {
			Pid     int
			Running bool
		}
	}
	if _, err := d.call(ctx, "GET", "/containers/"+url.PathEscape(id)+"/json", nil, &info); err != nil {
		return 0, err
	}
	if !info.State.Running || info.State.Pid == 0 {
		return 0, fmt.Errorf("container %s is not running", id)
	}
	return info.State.Pid, nil
}

// Exec runs a command in a container and returns its combined output and exit code.
func (d *Docker) Exec(ctx context.Context, id string, cmd ...string) (string, int, error) {
	var ex struct{ Id string }
	if _, err := d.call(ctx, "POST", "/containers/"+url.PathEscape(id)+"/exec",
		map[string]any{"Cmd": cmd, "AttachStdout": true, "AttachStderr": true, "Tty": true}, &ex); err != nil {
		return "", -1, err
	}
	out, err := d.call(ctx, "POST", "/exec/"+ex.Id+"/start", map[string]any{"Detach": false, "Tty": true}, nil)
	if err != nil {
		return string(out), -1, err
	}
	var st struct{ ExitCode int }
	if _, err := d.call(ctx, "GET", "/exec/"+ex.Id+"/json", nil, &st); err != nil {
		return string(out), -1, err
	}
	return strings.ReplaceAll(string(out), "\r\n", "\n"), st.ExitCode, nil
}

// ExecDetached starts a command in a container and returns at once; it runs until it exits (a
// packet capture beside a switch's daemons, say).
func (d *Docker) ExecDetached(ctx context.Context, id string, cmd ...string) error {
	var ex struct{ Id string }
	if _, err := d.call(ctx, "POST", "/containers/"+url.PathEscape(id)+"/exec", map[string]any{"Cmd": cmd}, &ex); err != nil {
		return err
	}
	_, err := d.call(ctx, "POST", "/exec/"+ex.Id+"/start", map[string]any{"Detach": true}, nil)
	return err
}

// Logs is a container's output so far (stdout and stderr, demultiplexed).
func (d *Docker) Logs(ctx context.Context, id string) (string, error) {
	b, err := d.call(ctx, "GET", "/containers/"+url.PathEscape(id)+"/logs?stdout=1&stderr=1", nil, nil)
	if err != nil {
		return "", err
	}
	var out bytes.Buffer
	for len(b) >= 8 && (b[0] == 1 || b[0] == 2) {
		n := int(binary.BigEndian.Uint32(b[4:8]))
		if 8+n > len(b) {
			break
		}
		out.Write(b[8 : 8+n])
		b = b[8+n:]
	}
	out.Write(b)
	return out.String(), nil
}

// Remove force-removes a container (by id or name); a missing one is not an error.
func (d *Docker) Remove(ctx context.Context, id string) error {
	_, err := d.call(ctx, "DELETE", "/containers/"+url.PathEscape(id)+"?force=1&v=1", nil, nil)
	if ae, ok := err.(*APIError); ok && ae.Status == http.StatusNotFound {
		return nil
	}
	return err
}

// leftoverGrace is how long create tries again after a container left under its name first got in
// its way.
var leftoverGrace = 10 * time.Second

// create creates a container, removing one an earlier start left under its name first, and returns
// its id.
//
// The engine goes on with a create whose caller is gone (a twin interrupted as it started). While
// it does, it can refuse to remove that container (Podman: "refusing to remove ... as it exists in
// libpod", Docker: a removal is in progress), or have none to remove yet and then refuse the new
// create (nameInUse). Both pass, so both are tried again, removal and create, for leftoverGrace.
func (d *Docker) create(ctx context.Context, name, platform string, body any) (string, error) {
	q := "name=" + url.QueryEscape(name)
	if platform != "" {
		q += "&platform=" + url.QueryEscape(platform)
	}
	within := ctx // from the first refusal, bounded
	var refusal error
	for wait := 100 * time.Millisecond; ; wait = min(2*wait, time.Second) {
		err := d.Remove(within, name)
		if err == nil {
			// not cut short by the bound: the engine would go on with it, and leave one more
			var created struct{ Id string }
			if _, err = d.call(ctx, "POST", "/containers/create?"+q, body, &created); err == nil {
				return created.Id, nil
			}
			if !nameInUse(err) {
				return "", err
			}
		}
		if refusal == nil {
			var cancel context.CancelFunc
			within, cancel = context.WithTimeout(ctx, leftoverGrace)
			defer cancel()
			refusal = err
		} else if within.Err() == nil {
			refusal = err // not the end of the wait itself, which says nothing of why
		}
		select {
		case <-within.Done():
			if ctx.Err() != nil && !errors.Is(refusal, ctx.Err()) {
				refusal = fmt.Errorf("%w (the engine's last answer: %w)", ctx.Err(), refusal)
			}
			return "", fmt.Errorf("the container %s an earlier start left is in the way: %w", name, refusal)
		case <-time.After(wait):
		}
	}
}

// nameInUse reports whether the engine refused a create because a container has its name. Docker
// answers 409. Podman 4.9 answers 500, with one of
//
//	container create: creating container storage: the container name "N" is already in use by ID. You have to remove that container to be able to reuse that name: that name is already in use
//	container create: name "N" is in use: container already exists
//
// the first also with " by an external entity" at its end.
func nameInUse(err error) bool {
	var ae *APIError
	if !errors.As(err, &ae) {
		return false
	}
	return ae.Status == http.StatusConflict || ae.Status == http.StatusInternalServerError &&
		(strings.Contains(ae.Message, "that name is already in use") || strings.Contains(ae.Message, "is in use: container already exists"))
}
