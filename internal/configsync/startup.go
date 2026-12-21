package configsync

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"time"
)

// MaxAttempts is how many starts a synced version gets. A start that ends
// in an error rolls back at once; this catches starts that crash instead.
const MaxAttempts = 2

// Starting is called before the service loads its config. It counts a
// start with a version not yet proven, and rolls that version back once it
// has had MaxAttempts starts.
func Starting(instance string, log *slog.Logger) {
	st, err := LoadStatus(instance)
	if err != nil || st.Pending == "" {
		return
	}
	if st.Attempts >= MaxAttempts {
		rollback(instance, st, fmt.Errorf("the service stopped during %d starts with it", st.Attempts), log)
		return
	}
	st.Attempts++
	if err := SaveStatus(instance, st); err != nil {
		log.Warn("config sync status not saved", "error", err.Error())
	}
}

// Failed is called when the service could not start. With a synced version
// not yet proven it puts the last good config back and returns true: start
// again. Otherwise it returns false and the error stands: also when the version
// was applied since this start, so it is not to blame. It stays, and systemd's
// restart tries it.
func Failed(instance string, cause error, log *slog.Logger) bool {
	st, err := LoadStatus(instance)
	if err != nil || st.Pending == "" {
		return false
	}
	if st.Attempts == 0 { // Starting has not seen it
		return false
	}
	return rollback(instance, st, cause, log)
}

// Started marks the version the service started with as good.
func Started(instance string, log *slog.Logger) {
	st, err := LoadStatus(instance)
	if err != nil || st.Pending == "" {
		return
	}
	log.Info("config sync: service started with the new config", "commit", Short(st.Pending))
	st.Commit, st.Pending, st.Attempts, st.Result, st.AppliedAt = st.Pending, "", 0, ResultApplied, time.Now()
	if err := SaveStatus(instance, st); err != nil {
		log.Warn("config sync status not saved", "error", err.Error())
	}
}

func rollback(instance string, st Status, cause error, log *slog.Logger) bool {
	good, err := os.ReadFile(LastGoodPath(instance))
	if errors.Is(err, fs.ErrNotExist) {
		log.Error("config sync: new config failed and there is no last good config to go back to", "commit", Short(st.Pending), "error", cause.Error())
		return false
	}
	if err != nil {
		log.Error("config sync: cannot read the last good config", "error", err.Error())
		return false
	}
	mode, gid := fs.FileMode(0o640), -1
	if fi, err := os.Stat(configPath(instance)); err == nil {
		mode = fi.Mode().Perm()
		gid = fileGID(fi)
	}
	if err := writeAtomic(configPath(instance), good, mode, gid); err != nil {
		log.Error("config sync: cannot put the last good config back", "error", err.Error())
		return false
	}
	log.Error("config sync: the service could not start with the new config; the last good config is back", "commit", Short(st.Pending), "error", cause.Error())
	st.Rejected, st.Result, st.Error, st.ErrorAt = st.Pending, ResultRolledBack, "the service did not start with it: "+cause.Error(), time.Now()
	st.Pending, st.Attempts = "", 0
	if err := SaveStatus(instance, st); err != nil {
		log.Warn("config sync status not saved", "error", err.Error())
	}
	return true
}
