package proxmox

import (
	"context"
	"errors"
	"fmt"
	"sort"

	gp "github.com/luthermonson/go-proxmox"
)

// Container (LXC) helpers, used for the cleanup sidecar.

// containerRef returns a request-free handle to an LXC.
func (p *Provider) containerRef(node string, vmid int) (*gp.Container, error) {
	if err := checkVM(node, vmid); err != nil {
		return nil, err
	}
	return p.client.NodeRef(node).ContainerRef(vmid), nil
}

// containerStatus returns the container with its runtime status and config
// loaded. It returns an error matching errVMNotFound when the container does
// not exist on node.
func (p *Provider) containerStatus(ctx context.Context, node string, vmid int) (*gp.Container, error) {
	c, err := p.containerRef(node, vmid)
	if err != nil {
		return nil, err
	}
	if err := c.Ping(ctx); err != nil {
		return nil, classifyVM(err)
	}
	return c, nil
}

// containerTask runs act on a container handle and returns the task UPID.
func (p *Provider) containerTask(node string, vmid int, act func(*gp.Container) (*gp.Task, error)) (string, error) {
	c, err := p.containerRef(node, vmid)
	if err != nil {
		return "", err
	}
	task, err := act(c)
	if err != nil {
		return "", classifyVM(err)
	}
	return upidOf(task), nil
}

// startContainer starts the container and returns the task UPID.
func (p *Provider) startContainer(ctx context.Context, node string, vmid int) (string, error) {
	return p.containerTask(node, vmid, func(c *gp.Container) (*gp.Task, error) { return c.Start(ctx) })
}

// stopContainer stops the container immediately and returns the task UPID.
func (p *Provider) stopContainer(ctx context.Context, node string, vmid int) (string, error) {
	return p.containerTask(node, vmid, func(c *gp.Container) (*gp.Task, error) { return c.Stop(ctx) })
}

// deleteContainer destroys the container with purge, forcing it when force is
// set (which stops a running container first, server side), and returns the
// task UPID.
func (p *Provider) deleteContainer(ctx context.Context, node string, vmid int, force bool) (string, error) {
	return p.containerTask(node, vmid, func(c *gp.Container) (*gp.Task, error) {
		return c.Delete(ctx, &gp.ContainerDeleteOptions{Force: gp.IntOrBool(force), Purge: true})
	})
}

// destroyContainer stops the container if it is running and deletes it with
// purge. A container that no longer exists is not an error.
func (p *Provider) destroyContainer(ctx context.Context, node string, vmid int) error {
	c, err := p.containerStatus(ctx, node, vmid)
	if errors.Is(err, errVMNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if c.Status == "running" {
		upid, err := p.stopContainer(ctx, node, vmid)
		if err == nil {
			err = p.wait(ctx, upid)
		}
		if err != nil {
			return fmt.Errorf("stopping: %w", err)
		}
	}
	upid, err := p.deleteContainer(ctx, node, vmid, false)
	if err == nil {
		err = p.wait(ctx, upid)
	}
	if err != nil {
		return fmt.Errorf("deleting: %w", err)
	}
	return nil
}

// sortByVMID orders cluster resources by VMID.
func sortByVMID(rs []*gp.ClusterResource) {
	sort.Slice(rs, func(i, j int) bool { return rs[i].VMID < rs[j].VMID })
}
