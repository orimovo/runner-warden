package tartvm

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/orimovo/runner-warden/internal/core"
)

// tartName is what a tart VM or OCI image name may hold before it is put in
// a shell command, quoted.
var tartName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]*$`)

// CleanupPlan lists what `runner-warden cleanup` could remove on this Mac:
// the guest's rebuildable caches (as the low-disk cleanup clears them) and,
// one by one, the Tart VMs and images nothing here uses.
func (h *Host) CleanupPlan(ctx context.Context) core.CleanupHost {
	r := h.CleanupNow(ctx, true, 0)
	busy := false
	if r.Error != "" && h.Up() && !h.idle() {
		// A job is running: plan from the last check instead of waiting.
		busy, r.Error, r.After = true, "", h.Disk()
		h.listUnusedVMs(ctx)
		r.After.Unused = h.Disk().Unused
	}
	ch := core.CleanupHost{Host: h.cfg.Name, Kind: "mac", Free: r.After.HostFree, Size: r.After.HostSize, DryRun: true, Error: r.Error}
	if r.Error != "" {
		return ch
	}
	ch.Note = guestNote(r.After)
	if busy {
		ch.Note += "; a job is running, so its caches are cleared when it finishes (--wait)"
	}
	var toolBytes int64
	for _, t := range r.Tools {
		toolBytes += t.Bytes
	}
	label := "guest caches: Xcode DerivedData, simulators, Homebrew, SwiftPM, CocoaPods"
	var extra []string
	if n := len(r.Tools); n > 0 {
		extra = append(extra, fmt.Sprintf("%d %s over the tool cache target", n, plural(n, "tool", "tools")))
	}
	if n := len(r.Abandoned); n > 0 {
		extra = append(extra, fmt.Sprintf("%d abandoned runner %s", n, plural(n, "folder", "folders")))
	}
	if len(extra) > 0 {
		label += "; " + strings.Join(extra, ", ")
	}
	// The caches' own size is only known once they are cleared.
	bytes := int64(-1)
	if toolBytes > 0 {
		bytes = toolBytes
	}
	ch.Items = append(ch.Items, core.CleanupItem{ID: "caches", Label: label, Bytes: bytes, Class: core.CleanAuto})
	for _, v := range r.After.Unused {
		kind := "Tart VM"
		if strings.EqualFold(v.Source, "oci") {
			kind = "image"
		}
		ch.Items = append(ch.Items, core.CleanupItem{ID: "vm:" + v.Name, Label: kind + " " + v.Name + " (" + v.Comment + ")", Bytes: v.Bytes, Class: core.CleanConfirm, Name: v.Name})
	}
	return ch
}

// CleanupRun carries out the picked items. VMs and images go only when
// their name is also in del, and only while tart still lists them as
// stopped and unused here.
func (h *Host) CleanupRun(ctx context.Context, ids, del []string, wait time.Duration) core.CleanupHost {
	ch := core.CleanupHost{Host: h.cfg.Name, Kind: "mac", Free: -1}
	before := h.Disk()
	if slices.Contains(ids, "caches") {
		r := h.CleanupNow(ctx, false, wait)
		if r.Error != "" {
			ch.Error = r.Error
			return ch
		}
		ch.Done = append(ch.Done, "caches")
		before = r.Before
	}
	for _, id := range ids {
		name, ok := strings.CutPrefix(id, "vm:")
		if !ok {
			continue
		}
		if !slices.Contains(del, name) {
			ch.Kept = append(ch.Kept, name+": not confirmed by name")
			continue
		}
		if err := h.deleteUnused(ctx, name); err != nil {
			ch.Kept = append(ch.Kept, name+": "+err.Error())
			continue
		}
		ch.Done = append(ch.Done, id)
	}
	f := h.measureFree(ctx)
	h.setPaused(h.lowSpace(f))
	after := h.Disk()
	ch.Free, ch.Size, ch.Note = after.HostFree, after.HostSize, guestNote(after)
	if before.HostFree >= 0 && after.HostFree > before.HostFree {
		ch.Freed = after.HostFree - before.HostFree
	}
	return ch
}

// deleteUnused deletes a Tart VM or image after checking, from a fresh
// listing, that it is still one runner-warden does not use and not running.
func (h *Host) deleteUnused(ctx context.Context, name string) error {
	if !tartName.MatchString(name) {
		return fmt.Errorf("not a tart name: %q", name)
	}
	h.listUnusedVMs(ctx)
	h.stateMu.Lock()
	unused := slices.ContainsFunc(h.disk.Unused, func(v core.TartVM) bool { return v.Name == name })
	h.stateMu.Unlock()
	if !unused {
		return fmt.Errorf("no longer listed as unused (running, configured here, or gone)")
	}
	core.CmdLog(ctx, "tart delete %s", name)
	_, errs, code, err := h.cfg.Cmd.Command(ctx, h.cfg.Tart+" delete '"+name+"'", "")
	if err != nil || code != 0 {
		return fmt.Errorf("tart delete: %s", strings.TrimSpace(fmt.Sprint(err, " ", tail(errs))))
	}
	h.log.Info("mac tart VM or image deleted on request", "host", h.cfg.Name, "vm", name)
	h.listUnusedVMs(ctx)
	return nil
}

func guestNote(d core.HostDisk) string {
	if d.GuestFree < 0 {
		return ""
	}
	return fmt.Sprintf("guest %s free of %s", gib(d.GuestFree), gib(d.GuestSize))
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
