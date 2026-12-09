package main

import (
	"log"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/PetukhovAlexey/openmagic/internal/config"
	"github.com/PetukhovAlexey/openmagic/internal/mouse"
)

// Recording the mice's traffic for a bug report or a replay test (package mouse,
// record.go): while the file %ProgramData%\openmagic\record exists (only administrators
// can make it), the service writes record-<date>-<time>.rec.gz next to it. Deleting the
// file finishes the recording.

var recording atomic.Pointer[mouse.Filter]

func recordFlag() string { return filepath.Join(config.Dir(), "record") }

// watchRecordFlag starts and stops the recording as the flag file comes and goes.
func watchRecordFlag(f *mouse.Filter) {
	for {
		_, err := os.Stat(recordFlag())
		on := err == nil
		switch {
		case on && recording.Load() == nil:
			name := filepath.Join(config.Dir(), "record-"+time.Now().Format("20060102-150405")+".rec.gz")
			file, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
			if err != nil {
				log.Printf("recording: %v", err)
				break
			}
			f.Record(file)
			recording.Store(f)
			log.Printf("recording the mice's traffic to %s", name)
		case !on && recording.Load() != nil:
			stopRecording()
		}
		time.Sleep(2 * time.Second)
	}
}

// stopRecording finishes the recording, if one runs (also when the service stops).
func stopRecording() {
	if f := recording.Swap(nil); f != nil {
		if err := f.StopRecording(); err != nil {
			log.Printf("recording: %v", err)
		} else {
			log.Printf("recording finished")
		}
	}
}
