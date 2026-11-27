//go:build !windows

package subprocess

import (
	"context"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestSignalHandling(t *testing.T) {
	var a []string
	a = append(a, "testscript/signal.sh")
	var file *os.File
	p, err := NewProcess("sh", a, "testscript/signal_out.txt", "")
	if err != nil {
		t.Error("Failed process creation: ", err)
	}

	err = p.Start(context.Background())
	if err != nil {
		t.Error("Failed to start process ", err)
	}

	time.Sleep(2 * time.Second)
	err = p.Reload()
	if err != nil {
		t.Error("Unable to Reload process: ", err)
	}

	time.Sleep(2 * time.Second)
	err = p.Signal(10)
	if err != nil {
		t.Error("Unable to Signal process: ", err)
	}

	ecode, err := p.Wait(context.Background())
	if err == nil {
		t.Error("Did not exit with an error")
	} else if ecode != 1 {
		t.Error("Exit code is not 1: ", ecode)
	}

	file, err = os.OpenFile("testscript/signal_out.txt", os.O_RDWR, 0o644)
	if err != nil {
		t.Error("Could not open file ", err)
	}

	defer func() { _ = file.Close() }()

	text := make([]byte, 1024)
	for {
		_, err = file.Read(text)
		// Break if finally arrived at end of file
		if err == io.EOF {
			break
		}

		// Break if error occurred
		if err != nil && err != io.EOF {
			t.Error("Error in reading file ", err)
		}
	}

	if !strings.Contains(string(text), "Called with signal 1") {
		t.Errorf("Reload failed. File output mismatch. Got %s", string(text))
	}

	if !strings.Contains(string(text), "Called with signal 10") {
		t.Errorf("Signal failed. File output mismatch. Got %s", string(text))
	}

	err = os.Remove("testscript/signal_out.txt")
	if err != nil {
		t.Error("Could not delete file ", err)
	}
}

// tests newprocess, start, stop, save, import, restart, wait.
func TestStopRestart(t *testing.T) {
	var a []string
	a = append(a, "testscript/stoprestart.sh")

	p, err := NewProcess("sh", a, "", "")
	if err != nil {
		t.Error("Failed process creation: ", err)
	}

	err = p.Start(context.Background())
	if err != nil {
		t.Error("Failed to start process: ", err)
	}

	err = p.Stop()
	if err != nil {
		t.Error("Failed to stop process: ", err)
	}

	err = p.Save("testscript/test2.yaml")
	if err != nil {
		t.Error("Failed to save process: ", err)
	}

	p, err = ImportProcess("testscript/test2.yaml")
	if err != nil {
		t.Error("Failed to import process: ", err)
	}

	err = p.Start(context.Background())
	if err != nil {
		t.Error("Failed to start process: ", err)
	}

	err = p.Restart(context.Background())
	if err != nil {
		t.Error("Failed to restart process: ", err)
	}

	exitcode, err := p.Wait(context.Background())
	if err != nil {
		t.Error("Could not wait for process: ", err)
	} else if exitcode != 0 {
		t.Errorf("Exit code expected to be 0 but got %d", exitcode)
	}

	err = os.Remove("testscript/test2.yaml")
	if err != nil {
		t.Error("Could not delete file: ", err)
	}
}

func TestProcessStartWaitExit(t *testing.T) {
	var a []string
	var file *os.File
	var exp string
	var text []byte
	a = append(a, "testscript/exit1.sh")
	p, err := NewProcess("sh", a, "testscript/out.txt", "")
	if err != nil {
		t.Error("Failed process creation: ", err)
	}

	err = p.Start(context.Background())
	if err != nil {
		t.Error("Failed to start process: ", err)
	}

	ecode, err := p.Wait(context.Background())
	if err == nil {
		t.Error("Did not exit with an error")
	} else if ecode != 1 {
		t.Error("Exit code is not 1: ", ecode)
	}

	file, err = os.OpenFile("testscript/out.txt", os.O_RDWR, 0o644)
	if err != nil {
		t.Error("Could not open file: ", err)
	}

	defer func() { _ = file.Close() }()

	exp = "hello again\nwaiting now\n"
	// Read file, line by line
	text = make([]byte, len(exp))
	for {
		_, err = file.Read(text)
		// Break if finally arrived at end of file
		if err == io.EOF {
			break
		}
		// Break if error occurred
		if err != nil && err != io.EOF {
			t.Error("Error reading file: ", err)
		}
	}

	if string(text) != exp {
		t.Errorf("File output mismatch Expected %s got %s", "hello again\nwaiting now\n", string(text))
	}

	// Cleanup
	err = os.Remove("testscript/out.txt")
	if err != nil {
		t.Error("Could not delete file: ", err)
	}
}

func TestStalePID(t *testing.T) {
	if bootID() == "" {
		t.Skip("Process identity verification requires /proc")
	}

	// Start a process whose PID will be reused by the imported record.
	victim, err := NewProcess("sleep", []string{"30"}, "", "")
	if err != nil {
		t.Fatal("Failed process creation: ", err)
	}

	err = victim.Start(context.Background())
	if err != nil {
		t.Fatal("Failed to start process: ", err)
	}

	defer func() { _ = victim.Stop() }()

	pidPath := "testscript/stale.yaml"
	defer func() { _ = os.Remove(pidPath) }()

	// Record a different process identity under the same PID.
	stale := &Process{Name: "dnsmasq", Args: []string{"--conf-file=foo"}, PID: victim.PID, StartTime: victim.StartTime + 1, BootID: victim.BootID}
	err = stale.Save(pidPath)
	if err != nil {
		t.Fatal("Failed to save process: ", err)
	}

	p, err := ImportProcess(pidPath)
	if err != nil {
		t.Fatal("Failed to import process: ", err)
	}

	for _, fn := range []func() error{p.Stop, p.Reload, func() error { return p.Signal(10) }} {
		err = fn()
		if err != ErrNotRunning {
			t.Fatalf("Expected ErrNotRunning for mismatched identity, got %v", err)
		}
	}

	// Same with a record lacking the identity but with a different command line.
	stale.StartTime = 0
	stale.BootID = ""
	err = stale.Save(pidPath)
	if err != nil {
		t.Fatal("Failed to save process: ", err)
	}

	p, err = ImportProcess(pidPath)
	if err != nil {
		t.Fatal("Failed to import process: ", err)
	}

	err = p.Stop()
	if err != ErrNotRunning {
		t.Fatalf("Expected ErrNotRunning for mismatched command line, got %v", err)
	}

	// The victim must still be running.
	_, err = victim.GetPid()
	if err != nil {
		t.Fatal("Victim process was signalled: ", err)
	}

	// A matching record must be able to stop the process.
	err = victim.Save(pidPath)
	if err != nil {
		t.Fatal("Failed to save process: ", err)
	}

	p, err = ImportProcess(pidPath)
	if err != nil {
		t.Fatal("Failed to import process: ", err)
	}

	err = p.Stop()
	if err != nil {
		t.Fatal("Failed to stop process through imported record: ", err)
	}

	_, err = victim.Wait(context.Background())
	if err == nil {
		t.Fatal("Expected process to have been killed")
	}
}

func TestNewProcessFromPID(t *testing.T) {
	if bootID() == "" {
		t.Skip("Process identity verification requires /proc")
	}

	// Start a process outside of this package.
	cmd := exec.Command("sleep", "30")
	err := cmd.Start()
	if err != nil {
		t.Fatal("Failed to start process: ", err)
	}

	defer func() { _ = cmd.Process.Kill() }()

	pidPath := "testscript/frompid.yaml"
	defer func() { _ = os.Remove(pidPath) }()

	signal := func(record *Process) error {
		err := record.Save(pidPath)
		if err != nil {
			t.Fatal("Failed to save process: ", err)
		}

		p, err := ImportProcess(pidPath)
		if err != nil {
			t.Fatal("Failed to import process: ", err)
		}

		return p.Signal(9)
	}

	// The record must hold the identity of the process and not just its PID.
	record := NewProcessFromPID(cmd.Path, cmd.Args[1:], cmd.Process.Pid)
	if record.StartTime == 0 || record.BootID == "" {
		t.Fatal("Process identity wasn't recorded")
	}

	// A record of an earlier process with the same PID must not reach the process.
	record.StartTime--
	err = signal(record)
	if err != ErrNotRunning {
		t.Fatalf("Expected ErrNotRunning for mismatched identity, got %v", err)
	}

	// The record of the process itself must.
	record.StartTime++
	err = signal(record)
	if err != nil {
		t.Fatal("Failed to signal process through imported record: ", err)
	}

	err = cmd.Wait()
	if err == nil {
		t.Fatal("Expected process to have been killed")
	}
}
