package docker

import (
	"context"
	"fmt"
	"sync"
)

// fakeRuntime is an in-memory Runtime for tests: no daemon required. It
// records containers, networks and the commands exec'd into each container.
type fakeRuntime struct {
	mu              sync.Mutex
	networks        map[string]bool
	containers      map[string]*Container
	nextIP          int
	nextPort        int
	execs           map[string][][]string // container name -> list of argv
	ports           map[string]int        // container name -> published host port
	removed         []string
	removedNetworks []string
	removedVolumes  []string
	cleanup         *CleanupOpts
	// volumes are the volumes that exist; RemoveVolume deletes from it.
	volumes map[string]bool
	// unmanagedNets lists networks without the klotho managed label.
	unmanagedNets map[string]bool
	// attached maps a container to the network it is on (for InspectNetwork).
	attached map[string]string
}

func newFakeRuntime() *fakeRuntime {
	return &fakeRuntime{
		volumes:       map[string]bool{},
		unmanagedNets: map[string]bool{},
		attached:      map[string]string{},
		networks:      map[string]bool{},
		containers:    map[string]*Container{},
		execs:         map[string][][]string{},
		ports:         map[string]int{},
		nextIP:        2,
		nextPort:      35000,
	}
}

func (f *fakeRuntime) EnsureNetwork(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.networks[name] = true
	return nil
}

func (f *fakeRuntime) RunNode(_ context.Context, opts RunOpts) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.containers[opts.Name]; ok {
		return "", fmt.Errorf("container %s already exists", opts.Name)
	}
	ip := fmt.Sprintf("172.18.0.%d", f.nextIP)
	f.nextIP++
	if opts.PublishAPIPort {
		f.ports[opts.Name] = f.nextPort
		f.nextPort++
	}
	f.attached[opts.Name] = opts.Network
	f.containers[opts.Name] = &Container{
		ID: "id-" + opts.Name, Name: opts.Name, Image: opts.Image,
		Running: true, Labels: opts.Labels, IP: ip,
	}
	return "id-" + opts.Name, nil
}

func (f *fakeRuntime) Exec(_ context.Context, name string, cmd []string, _ []byte) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.containers[name]; !ok {
		return "", fmt.Errorf("no such container %s", name)
	}
	f.execs[name] = append(f.execs[name], cmd)
	return "", nil
}

func (f *fakeRuntime) List(_ context.Context, selector map[string]string) ([]Container, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Container
	for _, c := range f.containers {
		match := true
		for k, v := range selector {
			if c.Labels[k] != v {
				match = false
				break
			}
		}
		if match {
			out = append(out, *c)
		}
	}
	return out, nil
}

func (f *fakeRuntime) Inspect(_ context.Context, name string) (Container, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.containers[name]
	if !ok {
		return Container{}, false, nil
	}
	return *c, true, nil
}

func (f *fakeRuntime) Remove(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.containers, name)
	f.removed = append(f.removed, name)
	return nil
}

func (f *fakeRuntime) RemoveVolume(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if name == "" {
		return nil
	}
	delete(f.volumes, name)
	f.removedVolumes = append(f.removedVolumes, name)
	return nil
}

func (f *fakeRuntime) PublishedPort(_ context.Context, name string, _ int) (string, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.ports[name]
	if !ok {
		return "", 0, fmt.Errorf("no published port for %s", name)
	}
	return "127.0.0.1", p, nil
}

func (f *fakeRuntime) RemoveNetwork(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch name {
	case "", "podman", "bridge", "host", "none":
		return nil
	}
	delete(f.networks, name)
	f.removedNetworks = append(f.removedNetworks, name)
	return nil
}

// InspectNetwork reports a fake network: labelled managed unless listed in
// unmanagedNets, with the containers whose network field names it.
func (f *fakeRuntime) InspectNetwork(_ context.Context, name string) (Network, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.networks[name] {
		return Network{}, false, nil
	}
	n := Network{Name: name, Labels: map[string]string{}}
	if !f.unmanagedNets[name] {
		n.Labels[ManagedLabelKey] = "true"
	}
	for cn := range f.containers {
		if f.attached[cn] == name {
			n.Containers = append(n.Containers, cn)
		}
	}
	return n, true, nil
}

func (f *fakeRuntime) VolumeExists(_ context.Context, name string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.volumes[name], nil
}

func (f *fakeRuntime) RunCleanup(_ context.Context, opts CleanupOpts) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o := opts
	f.cleanup = &o
	name := opts.Name
	f.containers[name] = &Container{
		ID: "id-" + name, Name: name, Running: true,
		Labels: map[string]string{CleanupLabelKey: opts.Cluster},
	}
	return "id-" + name, nil
}

func (f *fakeRuntime) execCount(container string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.execs[container])
}
