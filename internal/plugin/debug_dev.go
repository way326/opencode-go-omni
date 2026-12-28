//go:build debug

package plugin

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const debugLogLimit int64 = 5 << 20

var debugMu sync.Mutex

// debugTrace accepts static messages and allowlisted diagnostic values only.
func debugTrace(format string, args ...any) {
	record := time.Now().Format(time.RFC3339Nano) + " " + fmt.Sprintf(format, args...) + "\n"
	writeDebugRecord(filepath.Join(filepath.Dir(os.Args[0]), "opencode-go-debug.log"), debugLogLimit, record)
}

func writeDebugRecord(path string, limit int64, record string) {
	debugMu.Lock()
	defer debugMu.Unlock()
	size := int64(len(record))
	if size > limit {
		return
	}
	if info, err := os.Stat(path); err == nil {
		if info.Size() > limit-size {
			backup := path + ".1"
			if err := os.Remove(backup); err != nil && !os.IsNotExist(err) {
				return
			}
			if err := os.Rename(path, backup); err != nil {
				return
			}
		}
	} else if !os.IsNotExist(err) {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(record)
}
