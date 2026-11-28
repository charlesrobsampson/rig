package lifecycle

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/charlesrobsampson/rig/internal/api"
	"github.com/charlesrobsampson/rig/internal/docker"
	"github.com/charlesrobsampson/rig/internal/domain"
	"github.com/charlesrobsampson/rig/internal/fsutil"
	"github.com/charlesrobsampson/rig/internal/state"
	"github.com/charlesrobsampson/rig/internal/usage"
)

const closeoutFile = "closeout.json"

// Transcript forms a closed ticket's transcripts go through, as closeout.json says.
const (
	transcriptsRaw        = "raw"
	transcriptsCompressed = "compressed"
	transcriptsDeleted    = "deleted"
)

// closeoutRecord is closeout.json (docs/formats.md §17): that the ticket was closed
// out, how much that freed, which form its transcripts are in, and the numbers `rig
// stats` takes from them, so that deleting the transcripts never changes a total.
type closeoutRecord struct {
	ClosedAt    time.Time                `json:"closed_at"`
	FinishedAt  time.Time                `json:"finished_at"`
	Abandoned   bool                     `json:"abandoned,omitempty"`
	BytesBefore int64                    `json:"bytes_before"`
	BytesAfter  int64                    `json:"bytes_after"`
	Transcripts string                   `json:"transcripts"`
	Agents      map[string]closeoutAgent `json:"agents,omitempty"`
}

type closeoutAgent struct {
	Tokens       api.TokenCount `json:"tokens"`
	Requests     int            `json:"requests"`
	Models       []string       `json:"models,omitempty"`
	AgentSeconds int64          `json:"agent_seconds"`
}

func readCloseout(dir string) (closeoutRecord, bool) {
	data, err := os.ReadFile(filepath.Join(dir, closeoutFile))
	if err != nil {
		return closeoutRecord{}, false
	}
	var r closeoutRecord
	if json.Unmarshal(data, &r) != nil {
		return closeoutRecord{}, false
	}
	return r, true
}

func writeCloseout(dir string, r closeoutRecord) error {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return fsutil.AtomicWrite(filepath.Join(dir, closeoutFile), append(data, '\n'))
}

// finishedAt says when a ticket finished: the move to done, or the abandonment. The
// zero time means it is still open.
func finishedAt(st state.State) (at time.Time, abandoned bool) {
	if st.AbandonedAt != nil {
		return *st.AbandonedAt, true
	}
	if st.Phase != domain.PhaseDone {
		return time.Time{}, false
	}
	at = st.UpdatedAt
	for _, tr := range st.Transitions {
		if tr.To == domain.PhaseDone {
			at = tr.At
		}
	}
	return at, false
}

// Closeout closes out finished tickets: it removes everything of them that can be
// rebuilt and keeps the record (docs/formats.md §17), then removes the rig images no
// open ticket uses and cuts the build cache down. A ticket that is not finished is
// refused. With AllDone it also applies retention to tickets already closed.
func (m *Manager) Closeout(ctx context.Context, p api.CloseoutParams) (api.CloseoutResult, error) {
	res := api.CloseoutResult{DryRun: p.DryRun, Tickets: []api.CloseoutTicket{}}
	switch {
	case p.ID == "" && !p.AllDone, p.ID != "" && p.AllDone:
		return res, invalid("closeout needs a ticket id or all_done")
	case p.ID != "":
		l, unlock, err := m.begin(p.ID)
		if err != nil {
			return res, err
		}
		defer unlock()
		if at, _ := finishedAt(l.state); at.IsZero() {
			return res, &api.Error{Code: api.CodeConflict, Message: fmt.Sprintf("ticket %q is not finished (it is in %s); closeout keeps only the record of a ticket that is done or abandoned", p.ID, l.state.Phase)}
		}
		ct := m.closeLocked(ctx, l, p.DryRun)
		if ct.Status == "failed" {
			return res, &api.Error{Code: api.CodeBlocked, Message: fmt.Sprintf("ticket %q: %s", p.ID, ct.Error)}
		}
		res.Tickets = append(res.Tickets, ct)
	default:
		entries, err := os.ReadDir(m.opts.Dir)
		if err != nil && !os.IsNotExist(err) {
			return res, err
		}
		for _, e := range entries {
			if !e.IsDir() || !domain.IsTicketDir(e.Name()) {
				continue
			}
			l, unlock, err := m.begin(e.Name())
			if err != nil {
				if _, closedOut := readCloseout(filepath.Join(m.opts.Dir, e.Name())); !closedOut {
					res.Tickets = append(res.Tickets, api.CloseoutTicket{ID: e.Name(), Status: "failed", Error: err.Error()})
				}
				continue
			}
			if at, _ := finishedAt(l.state); !at.IsZero() {
				res.Tickets = append(res.Tickets, m.closeLocked(ctx, l, p.DryRun))
			}
			unlock()
		}
	}
	for _, t := range res.Tickets {
		res.BytesFreed += t.BytesBefore - t.BytesAfter
	}
	pr := m.pruneImages(ctx, p.DryRun)
	res.Images, res.BuildCache, res.Errors = pr.images, pr.cache, pr.errors
	for _, img := range pr.images {
		res.BytesFreed += img.Bytes
	}
	if pr.cache != nil {
		res.BytesFreed += pr.cache.Before - pr.cache.After
	}
	return res, nil
}

// closeLocked closes out one finished ticket whose lock is held. It never loses work: a
// checkout that still holds something blocks it, like a stop. A ticket already closed
// only has retention applied to its transcripts.
func (m *Manager) closeLocked(ctx context.Context, l loaded, dry bool) (out api.CloseoutTicket) {
	out = api.CloseoutTicket{ID: l.id, Status: "closed"}
	fail := func(err error) api.CloseoutTicket {
		out.Status, out.Error = "failed", err.Error()
		return out
	}
	finished, abandoned := finishedAt(l.state)
	rec, closed := readCloseout(l.dir)
	if closed {
		out.Status = "unchanged"
	}
	out.BytesBefore = dirSize(l.dir)
	cfg := m.opts.Global.Closeout.WithDefaults()

	var planned []string // what a dry run says it would remove
	if !closed {
		if dry {
			for _, svc := range l.ticket.Services {
				if path := l.state.Services[svc.Name].Checkout.Path; path != "" && exists(path) {
					planned = append(planned, path)
					out.Removed = append(out.Removed, "checkout "+svc.Name)
				}
			}
		} else {
			res, err := m.stopLocked(ctx, l, api.TicketStopParams{ID: l.id})
			var apiErr *api.Error
			if errors.As(err, &apiErr) && apiErr.Code == api.CodeConflict && strings.Contains(apiErr.Message, "nothing to stop") {
				err = nil
			}
			if err != nil {
				return fail(err)
			}
			for _, r := range res.Resources {
				out.Removed = append(out.Removed, r)
			}
			for _, s := range res.Services {
				if s.Removed {
					out.Removed = append(out.Removed, "checkout "+s.Service)
				}
			}
		}
		for _, d := range rebuildableDirs(l.dir) {
			out.Removed = append(out.Removed, filepath.ToSlash(strings.TrimPrefix(d, l.dir+string(filepath.Separator))))
			if dry {
				planned = append(planned, d)
			} else if err := os.RemoveAll(d); err != nil {
				return fail(fmt.Errorf("remove %s: %w", d, err))
			}
		}
		rec = closeoutRecord{FinishedAt: finished, Abandoned: abandoned, Transcripts: transcriptsRaw}
	}

	age := m.opts.Clock.Now().Sub(finished)
	day := 24 * time.Hour
	switch {
	case age >= time.Duration(cfg.TranscriptsKeepDays)*day:
		// The numbers are saved, and the record says the transcripts are gone, before the
		// first one is removed: a failure or a crash part-way leaves stats on the saved
		// numbers, and a later run finishes the deleting.
		if rec.Transcripts != transcriptsDeleted && rec.Agents == nil {
			rec.Agents = m.snapshotAgents(l)
		}
		if !dry {
			if !closed {
				rec.ClosedAt, rec.BytesBefore = m.opts.Clock.Now(), out.BytesBefore
			}
			rec.Transcripts = transcriptsDeleted
			if err := writeCloseout(l.dir, rec); err != nil {
				return fail(fmt.Errorf("write %s: %w", closeoutFile, err))
			}
			closed = true
		}
		n, err := m.sweepTranscripts(l.dir, dry, true)
		if err != nil {
			return fail(err)
		}
		out.Deleted = n
		if !dry {
			pruneEmptyDirs(l.dir)
		}
	case age >= time.Duration(cfg.TranscriptsRawDays)*day && rec.Transcripts == transcriptsRaw:
		n, err := m.sweepTranscripts(l.dir, dry, false)
		if err != nil {
			return fail(err)
		}
		out.Compressed = n
		if !dry {
			rec.Transcripts = transcriptsCompressed
		}
	}
	if closed && out.Status == "unchanged" && out.Compressed == 0 && out.Deleted == 0 {
		return out
	}
	if closed {
		out.Status = "retention"
	}

	if dry {
		out.BytesAfter = out.BytesBefore
		for _, d := range planned {
			out.BytesAfter -= dirSize(d)
		}
		return out
	}
	if rec.Agents == nil {
		rec.Agents = m.snapshotAgents(l)
	}
	out.BytesAfter = dirSize(l.dir)
	if !closed {
		rec.ClosedAt, rec.BytesBefore = m.opts.Clock.Now(), out.BytesBefore
	}
	rec.BytesAfter = out.BytesAfter
	if err := writeCloseout(l.dir, rec); err != nil {
		return fail(fmt.Errorf("write %s: %w", closeoutFile, err))
	}
	return out
}

// snapshotAgents keeps each agent's transcript numbers while the transcripts exist.
func (m *Manager) snapshotAgents(l loaded) map[string]closeoutAgent {
	out := map[string]closeoutAgent{}
	for _, name := range agentNames(l.ticket, l.state) {
		if t, err := m.transcript(agentConfigDir(l.dir, name)); err == nil && t.Requests > 0 {
			out[name] = closeoutAgent{Tokens: api.TokenCount(t.Tokens), Requests: t.Requests, Models: t.Models, AgentSeconds: t.WorkSeconds}
		}
	}
	return out
}

// rebuildableDirs are each agent configuration directory's plugins, caches and
// backups: Claude Code installs them again when they are missing.
func rebuildableDirs(ticketDir string) []string {
	var dirs []string
	roles, _ := os.ReadDir(filepath.Join(ticketDir, ".rig-claude"))
	for _, r := range roles {
		for _, name := range []string{"plugins", "cache", "backups"} {
			if d := filepath.Join(ticketDir, ".rig-claude", r.Name(), name); exists(d) {
				dirs = append(dirs, d)
			}
		}
	}
	return dirs
}

// sweepTranscripts compresses (the raw ones) or deletes (all) the transcripts of the
// ticket's agents, and counts the files it applied to. A dry run only counts.
func (m *Manager) sweepTranscripts(ticketDir string, dry, remove bool) (int, error) {
	n := 0
	root := filepath.Join(ticketDir, ".rig-claude")
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		raw, gz := strings.HasSuffix(path, ".jsonl"), strings.HasSuffix(path, usage.GzipSuffix)
		if !raw && !gz || !strings.Contains(path, string(filepath.Separator)+"projects"+string(filepath.Separator)) || (gz && !remove) {
			return nil
		}
		n++
		switch {
		case dry:
			return nil
		case remove:
			return m.removeFile(path)
		}
		return compressFile(path)
	})
	return n, err
}

// pruneEmptyDirs removes the directories under each agent's projects directory that
// deleting the transcripts left empty.
func pruneEmptyDirs(ticketDir string) {
	roles, _ := os.ReadDir(filepath.Join(ticketDir, ".rig-claude"))
	for _, r := range roles {
		root := filepath.Join(ticketDir, ".rig-claude", r.Name(), "projects")
		var dirs []string
		filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				dirs = append(dirs, p)
			}
			return nil
		})
		for i := len(dirs) - 1; i >= 0; i-- {
			os.Remove(dirs[i]) // fails, harmlessly, while it holds anything
		}
	}
}

// compressFile gzips a raw transcript beside itself and removes the original only once
// the compressed file is complete, so a crash leaves both (which readers count once).
func compressFile(path string) error {
	in, err := os.Open(path)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := path + ".gz.tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	zw := gzip.NewWriter(out)
	_, err = io.Copy(zw, in)
	if cerr := zw.Close(); err == nil {
		err = cerr
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return fmt.Errorf("compress %s: %w", path, err)
	}
	if err := os.Rename(tmp, path+".gz"); err != nil {
		return err
	}
	return os.Remove(path)
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// dirSize is the bytes of the regular files under dir, not following symlinks.
func dirSize(dir string) int64 {
	var n int64
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				n += info.Size()
			}
		}
		return nil
	})
	return n
}

type imagePrune struct {
	images []api.CloseoutImage
	cache  *api.CloseoutCache
	errors []string
}

// pruneImages removes the vessel's images that nothing needs and cuts the build cache
// down. An image is kept when a container uses it (any ticket's, open or not), when it
// was built for a ticket that is still open, and, for the images tickets share (the
// agent and proxy images, one per content hash), when it is the newest of its kind.
// Docker's own scoping means an image rig did not build for this vessel is never seen.
func (m *Manager) pruneImages(ctx context.Context, dry bool) (out imagePrune) {
	d := m.opts.Docker
	if d == nil {
		return out
	}
	fail := func(what string, err error) imagePrune {
		out.errors = append(out.errors, fmt.Sprintf("%s: %v", what, err))
		return out
	}
	images, err := d.ListImages(ctx, nil)
	if err != nil {
		return fail("list images", err)
	}
	containers, err := d.ListContainers(ctx, nil)
	if err != nil {
		return fail("list containers", err)
	}
	inUse := map[string]bool{}
	for _, c := range containers {
		inUse[c.Image] = true
	}
	newest := map[string]docker.ImageInfo{}
	// Only what rig built carries its labels; anything else is not ours to remove.
	rigOwned := images[:0:0]
	for _, img := range images {
		if img.Labels[docker.LabelRole] != "" || img.Labels[docker.LabelTicket] != "" {
			rigOwned = append(rigOwned, img)
		}
	}
	images = rigOwned
	for _, img := range images {
		kind := imageKind(img.Ref)
		if cur, ok := newest[kind]; !ok || img.Created.After(cur.Created) || (img.Created.Equal(cur.Created) && img.Ref > cur.Ref) {
			newest[kind] = img
		}
	}
	for _, img := range images {
		if inUse[img.Ref] {
			continue
		}
		if id := img.Labels[docker.LabelTicket]; id != "" {
			if m.ticketOpen(id) {
				continue
			}
		} else if newest[imageKind(img.Ref)].Ref == img.Ref {
			continue
		}
		if !dry {
			if err := d.RemoveImage(ctx, img.Ref); err != nil {
				out.errors = append(out.errors, fmt.Sprintf("remove image %s: %v", img.Ref, err))
				continue
			}
		}
		out.images = append(out.images, api.CloseoutImage{Ref: img.Ref, Bytes: img.Size})
	}
	sort.Slice(out.images, func(i, j int) bool { return out.images[i].Ref < out.images[j].Ref })

	keep := int64(m.opts.Global.Closeout.WithDefaults().BuildCacheKeepGB) << 30
	before, err := d.DiskUsage(ctx)
	if err != nil {
		return fail("measure the build cache", err)
	}
	out.cache = &api.CloseoutCache{Before: before.BuildCacheBytes, After: min(before.BuildCacheBytes, keep)}
	if !dry && before.BuildCacheBytes > keep {
		if err := d.PruneBuildCache(ctx, keep); err != nil {
			out.cache = nil
			return fail("cut down the build cache", err)
		}
		if after, err := d.DiskUsage(ctx); err == nil {
			out.cache.After = after.BuildCacheBytes
		}
	}
	return out
}

// imageKind is what an image is for, whichever build of it: its repository.
func imageKind(ref string) string {
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		return ref[:i]
	}
	return ref
}

// ticketOpen says whether a ticket exists and is not closed out.
func (m *Manager) ticketOpen(id string) bool {
	dir := filepath.Join(m.opts.Dir, id)
	if _, err := os.Stat(filepath.Join(dir, "state.json")); err != nil {
		return false
	}
	_, closed := readCloseout(dir)
	return !closed
}

// GC reports the disk this vessel's tickets and images use, and what Docker holds in
// all (its images and build cache are shared with whatever else uses Docker).
func (m *Manager) GC(ctx context.Context) api.GCResult {
	var res api.GCResult
	entries, _ := os.ReadDir(m.opts.Dir)
	for _, e := range entries {
		dir := filepath.Join(m.opts.Dir, e.Name())
		if _, err := os.Stat(filepath.Join(dir, "state.json")); !e.IsDir() || !domain.IsTicketDir(e.Name()) || err != nil {
			continue
		}
		if _, closed := readCloseout(dir); closed {
			res.Tickets.Closed++
			res.Tickets.ClosedBytes += dirSize(dir)
		} else {
			res.Tickets.Open++
			res.Tickets.OpenBytes += dirSize(dir)
		}
	}
	if m.opts.Docker == nil {
		return res
	}
	if images, err := m.opts.Docker.ListImages(ctx, nil); err != nil {
		res.Warnings = append(res.Warnings, "list images: "+err.Error())
	} else {
		for _, img := range images {
			res.Images.Count++
			res.Images.Bytes += img.Size
		}
	}
	if u, err := m.opts.Docker.DiskUsage(ctx); err != nil {
		res.Warnings = append(res.Warnings, "measure Docker: "+err.Error())
	} else {
		res.DockerImageBytes, res.BuildCacheBytes = u.ImageBytes, u.BuildCacheBytes
	}
	return res
}
