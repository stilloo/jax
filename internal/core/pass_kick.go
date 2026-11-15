package core

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// passKickName is the file a command creates to ask the timer loop for an
// early pass. The loop removes it before each pass, so a kick that lands
// while a pass runs still triggers the next one.
const passKickName = "pass.kick"

// passKickMinGap is the shortest wait, in seconds, between two passes, so a
// burst of agent commands produces one early pass rather than a storm.
const passKickMinGap = 3

// KickPass asks the timer loop to run its next pass now. It is best effort:
// a failure only means the pass waits for the end of its interval.
func (f Factory) KickPass() {
	os.WriteFile(filepath.Join(filepath.Dir(f.Store.Path), passKickName), nil, 0600)
}

// timerScript is the loop the timer runs: a pass, then a wait that ends at
// the interval or, after the minimum gap, as soon as a kick file appears. A
// pass skipped because another holds the lock may have missed the kicked
// change, so the loop restores the kick and tries again after the gap.
func timerScript(storeDir string, seconds int64) string {
	kick := "'" + strings.ReplaceAll(filepath.Join(storeDir, passKickName), "'", `'"'"'`) + "'"
	return "while true; do rm -f " + kick + "; out=$(jax pass); printf '%s\\n' \"$out\"; case \"$out\" in *'pass already running'*) : > " + kick + ";; esac; i=0; while [ $i -lt " + strconv.FormatInt(seconds, 10) + " ]; do sleep 1; i=$((i+1)); if [ $i -ge " + strconv.Itoa(passKickMinGap) + " ] && [ -e " + kick + " ]; then break; fi; done; done"
}

