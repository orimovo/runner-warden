package tartvm

import "strconv"

// A runner's files are in a job slot's dir, ~/rw/<instance>/slots/<n>, and
// runners/<name> links to it. Build caches record absolute paths (GitHub's cache
// hashes them into its version, rust-cache puts CARGO_HOME in its key), so the
// path is the slot's and the next job finds what the last one saved. The link
// says who holds a slot, so a restarted daemon still knows. Nothing in the dir
// outlives its job. Runners started before slots have a real runners/<name>.

// extraSlots are tried once a host's own slots are taken: a dir that could not
// be removed yet keeps its slot, and must not stop jobs.
const extraSlots = 8

// slotOf is a shell function that prints the dir behind a runner's path: the slot
// it links to, or the path itself. Only a slot's own path is followed, never
// another target. $B is the instance dir.
const slotOf = `slot_of() {
  t=$(readlink "$1" 2>/dev/null) || t=
  if [ -n "$t" ] && [ "$t" = "$B/slots/${t##*/}" ]; then printf '%s' "$t"; else printf '%s' "$1"; fi
}
`

// wipe is a shell function that kills what still names a dir, by command or
// environment (ps -E: a build daemon that left the job's process tree has its
// GITHUB_WORKSPACE), and removes the dir. The next job gets the same path, so
// nothing may still write to it. The dir goes to awk on stdin, or awk would
// find itself.
const wipe = `wipe() {
  for i in 1 2 3 4 5; do
    pids=$({ printf '%s/\n' "$1"; ps -A -E -o pid=,command= 2>/dev/null; } | awk 'NR==1 {dir=$0; next} index($0, dir) {print $1}')
    [ -n "$pids" ] || break
    kill -9 $pids 2>/dev/null
    sleep 0.2
  done
  rm -rf "$1"
}
`

// takeSlotScript sets D to the lowest slot no other runner holds, emptied. $L is
// the runner's own path. The caller holds maint, so no two jobs pick at once.
func takeSlotScript(slots int) string {
	return slotOf + wipe + `mkdir -p "$B/runners" "$B/slots"
rm -rf "$L"
D= n=1
while [ -z "$D" ] && [ "$n" -le ` + strconv.Itoa(max(slots, 1)+extraSlots) + ` ]; do
  D="$B/slots/$n" n=$((n+1))
  for l in "$B/runners/"*; do
    if [ -L "$l" ] && [ ! -d "$l" ]; then rm -f "$l"; fi
    if [ "$(slot_of "$l")" = "$D" ]; then D=; break; fi
  done
  if [ -n "$D" ] && ! wipe "$D"; then D=; fi
done
[ -n "$D" ] || { echo "no free job slot" >&2; exit 1; }
`
}
