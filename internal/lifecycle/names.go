package lifecycle

import (
	"context"
	"errors"
	"fmt"

	"github.com/charlesrobsampson/rig/internal/config"
	"github.com/charlesrobsampson/rig/internal/docker"
	"github.com/charlesrobsampson/rig/internal/domain"
)

// Container names say, in `docker ps`, whose a container is and what it is for
// (docs/formats.md §7). They are only names: rig finds its containers by their labels
// (findContainer), never by name, so a container made under an older name is still found.

// vessel is the name this daemon's vessel goes by in container names and labels.
func (m *Manager) vessel() string {
	if m.opts.Vessel != "" {
		return m.opts.Vessel
	}
	return config.DefaultVessel
}

// AgentRole is the rig.role of the agent container of a service: the reviewer and the
// tester have their own, every other service's agent is a coder.
func AgentRole(service string) string {
	switch service {
	case domain.ReviewerService:
		return docker.RoleReviewer
	case domain.TesterService:
		return docker.RoleTester
	}
	return docker.RoleCoder
}

// AgentContainerName is rig-<vessel>-<ticket>-<role>, with -<service> appended for a
// coder when the ticket has more than one service.
func AgentContainerName(vessel, ticket string, t domain.Ticket, service string) string {
	role := AgentRole(service)
	name := "rig-" + vessel + "-" + ticket + "-" + role
	if role == docker.RoleCoder && len(t.Services) > 1 {
		name += "-" + service
	}
	return name
}

func ServiceContainerName(vessel, ticket, service string) string {
	return "rig-" + vessel + "-" + ticket + "-svc-" + service
}

func DependencyName(vessel, ticket, name string) string {
	return "rig-" + vessel + "-" + ticket + "-dep-" + name
}

func ProxyName(vessel, ticket string) string { return "rig-" + vessel + "-" + ticket + "-egress" }

// imageTag names the image a service is built into: rig-<vessel>-<ticket>-<service>.
// Image tags are shared by every rig home on one Docker, so like network names they
// carry the vessel. An image built under the older rig-<ticket>-<service> is found by
// its labels (serviceImage), not by this name.
func (m *Manager) imageTag(ticket, service string) string {
	return "rig-" + m.vessel() + "-" + ticket + "-" + service + ":latest"
}

// serviceImage is the image the ticket's service was built into, found by its labels so
// an image made under an older name is still used. It is the newest of them, or the
// current name when none is labelled. A failed listing is an error, not a silent
// fallback to a name an older image would not have.
func (m *Manager) serviceImage(ctx context.Context, ticket, service string) (string, error) {
	tag := m.imageTag(ticket, service)
	list, err := m.opts.Docker.ListImages(ctx, docker.Labels(ticket, service, docker.RoleService))
	if err != nil {
		return "", dockerError(fmt.Sprintf("ticket %q: look up the image of service %q", ticket, service), err)
	}
	var best *docker.ImageInfo
	for i, img := range list {
		if img.Ref == tag {
			return tag, nil
		}
		if best == nil || img.Created.After(best.Created) {
			best = &list[i]
		}
	}
	if best != nil {
		return best.Ref, nil
	}
	return tag, nil
}

func (m *Manager) agentName(t domain.Ticket, service string) string {
	return AgentContainerName(m.vessel(), t.ID, t, service)
}
func (m *Manager) serviceName(ticket, service string) string {
	return ServiceContainerName(m.vessel(), ticket, service)
}
func (m *Manager) dependencyName(ticket, name string) string {
	return DependencyName(m.vessel(), ticket, name)
}
func (m *Manager) proxyName(ticket string) string { return ProxyName(m.vessel(), ticket) }

// labels are what every container of a ticket carries: who it is (ticket, service,
// role) and what it is for (vessel, title, phase at creation).
func (m *Manager) labels(l loaded, service, role string) map[string]string {
	return docker.Meta(docker.Labels(l.id, service, role), m.vessel(), l.ticket.Title, string(l.state.Phase))
}

// findContainer looks a ticket's container up by its labels: its ticket, the class of
// its role (an old "agent" is a coder, reviewer or tester, an old "proxy" is the
// egress proxy) and its service. Several matches (a leftover) give the running one,
// then the first. Not found is false with no error.
func (m *Manager) findContainer(ctx context.Context, ticket, role, service string) (docker.ContainerInfo, bool, error) {
	labels := map[string]string{docker.LabelTicket: ticket}
	if service != "" {
		labels[docker.LabelService] = service
	}
	list, err := m.opts.Docker.ListContainers(ctx, labels)
	if err != nil {
		return docker.ContainerInfo{}, false, err
	}
	var best *docker.ContainerInfo
	for i, c := range list {
		if docker.Class(c.Labels[docker.LabelRole]) != docker.Class(role) || c.Labels[docker.LabelService] != service {
			continue
		}
		if best == nil || (c.State == docker.StateRunning && best.State != docker.StateRunning) {
			best = &list[i]
		}
	}
	if best == nil {
		return docker.ContainerInfo{}, false, nil
	}
	return *best, true, nil
}

// removeContainers removes every container of the ticket with that role class and
// service (more than one only when something left a stray). Gone already is fine.
func (m *Manager) removeContainers(ctx context.Context, ticket, role, service string) error {
	list, err := m.opts.Docker.ListContainers(ctx, map[string]string{docker.LabelTicket: ticket})
	if err != nil {
		return err
	}
	var failures []error
	for _, c := range list {
		if docker.Class(c.Labels[docker.LabelRole]) != docker.Class(role) || c.Labels[docker.LabelService] != service {
			continue
		}
		if err := m.opts.Docker.RemoveContainer(ctx, c.ID, true); err != nil && !errors.Is(err, docker.ErrNotFound) {
			failures = append(failures, fmt.Errorf("%s: %w", c.Name, err))
		}
	}
	return errors.Join(failures...)
}
