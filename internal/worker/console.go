package worker

import (
	"errors"
	"os"
)

// Root in a box writes its console as fast as it likes, to the machine's disk:
// past maxConsoleBytes only the last keptConsoleBytes stay.
const (
	maxConsoleBytes  = 32 << 20
	keptConsoleBytes = 1 << 20
)

// TrimConsole cuts the console log of box id down once it is too long. What runs
// the box appends to the file, so it goes on writing after what is kept.
func (w *Worker) TrimConsole(id string) error {
	f, err := os.OpenFile(w.ConsolePath(id), os.O_RDWR|os.O_APPEND, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.Size() <= maxConsoleBytes {
		return err
	}
	tail := make([]byte, keptConsoleBytes)
	if _, err := f.ReadAt(tail, fi.Size()-keptConsoleBytes); err != nil {
		return err
	}
	if err := f.Truncate(0); err != nil {
		return err
	}
	_, err = f.Write(tail)
	return err
}
