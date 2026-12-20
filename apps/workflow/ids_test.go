package workflow

import (
	"encoding/hex"
	"strconv"
	"strings"
)

// machineID is the device id the registry issued the test machine called name: the hex of
// the name, padded with zeros to the 32 digits an id carries, so a queue in a test reads
// as the machine it names. A queue names a machine by this and never by the name.
func machineID(name string) string {
	h := hex.EncodeToString([]byte(name))
	return "dev_" + h + strings.Repeat("0", 32-len(h))
}

// hostQ is the queue a worker polls for the machine called name at priority p.
func hostQ(name string, p int) string { return "queue:" + machineID(name) + ".p" + strconv.Itoa(p) }
