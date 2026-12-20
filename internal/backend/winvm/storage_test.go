package winvm

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// A member that is up is measured; once it is down the last measurement
// stands; one never measured reports ErrDown.
func TestDiskUseMeasuresAndRemembers(t *testing.T) {
	f := newHostFixture(t)
	ctx := context.Background()
	if _, err := f.pool.DiskUse(ctx, "pc"); !errors.Is(err, ErrDown) {
		t.Fatalf("down and never measured: %v", err)
	}
	f.ex.handler = func(s, _ string) (string, string, int, error) {
		if strings.Contains(s, "work=$w") {
			return "work=1234 free=5000 size=9000\n", "", 0, nil
		}
		return defaultGuest(s)
	}
	f.setUp("pc", time.Now())
	u, err := f.pool.DiskUse(ctx, "pc")
	if err != nil || u != (DiskUse{Work: 1234, Free: 5000, Size: 9000}) {
		t.Fatalf("%+v %v", u, err)
	}
	f.pool.mu.Lock()
	f.pool.up["pc"] = false
	f.pool.mu.Unlock()
	if u, err := f.pool.DiskUse(ctx, "pc"); err != nil || u.Work != 1234 {
		t.Fatalf("last measurement: %+v %v", u, err)
	}
}

func TestStorageScriptQuotesRoot(t *testing.T) {
	s := storageScript(`C:\it's`)
	if !strings.Contains(s, `$root='C:\it''s'`) {
		t.Fatal(s)
	}
	if _, err := parseDiskUse("nothing here"); err == nil {
		t.Fatal("unparseable output must fail")
	}
}
