package winvm

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"
)

// DiskUse is what runner-warden keeps on a Windows machine: the job folders
// under windows.work_dir (and kept work folders), with the free and total
// bytes of their drive. -1 is unknown.
type DiskUse struct {
	Work int64
	Free int64
	Size int64
}

// storageScript sizes $root and its drive, read-only.
func storageScript(root string) string {
	return `$ErrorActionPreference='SilentlyContinue'
$root=` + psq(root) + `
$w=0; if (Test-Path -LiteralPath $root) { $m=Get-ChildItem -LiteralPath $root -Recurse -Force -File | Measure-Object Length -Sum; if ($m.Sum) { $w=[long]$m.Sum } }
$q=Split-Path -Qualifier $root; $d=Get-CimInstance Win32_LogicalDisk -Filter "DeviceID='$q'"
$f=-1; $s=-1; if ($d) { $f=[long]$d.FreeSpace; $s=[long]$d.Size }
"work=$w free=$f size=$s"
`
}

func parseDiskUse(out string) (DiskUse, error) {
	u := DiskUse{Work: -1, Free: -1, Size: -1}
	seen := false
	for _, f := range strings.Fields(out) {
		k, v, ok := strings.Cut(f, "=")
		if !ok {
			continue
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			continue
		}
		switch k {
		case "work":
			u.Work, seen = n, true
		case "free":
			u.Free = n
		case "size":
			u.Size = n
		}
	}
	if !seen {
		return u, errors.New("unparseable disk use")
	}
	return u, nil
}

// diskUseTimeout bounds a measurement: a plan waits for it.
const diskUseTimeout = 90 * time.Second

// ErrDown means the machine is not up, and was never measured.
var ErrDown = errors.New("winvm: not up, and not measured yet")

// DiskUse measures a member's work folders and drive while it is up, and
// otherwise returns the last measurement (ErrDown when there is none).
func (p *Pool) DiskUse(ctx context.Context, vm string) (DiskUse, error) {
	v, err := p.vm(vm)
	if err != nil {
		return DiskUse{}, err
	}
	last := func() (DiskUse, error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if u, ok := p.diskUse[vm]; ok {
			return u, nil
		}
		return DiskUse{Work: -1, Free: -1, Size: -1}, ErrDown
	}
	if !p.Up(vm) {
		return last()
	}
	out, err := p.runScript(ctx, v, storageScript(p.cfg.Windows.WorkDir), "", diskUseTimeout)
	if err != nil {
		if u, lerr := last(); lerr == nil {
			return u, nil
		}
		return DiskUse{Work: -1, Free: -1, Size: -1}, err
	}
	u, err := parseDiskUse(out)
	if err != nil {
		return u, err
	}
	p.mu.Lock()
	if p.diskUse == nil {
		p.diskUse = map[string]DiskUse{}
	}
	p.diskUse[vm] = u
	p.mu.Unlock()
	return u, nil
}
