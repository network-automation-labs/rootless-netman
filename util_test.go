package netman

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/containernetworking/plugins/pkg/ns"
	"golang.org/x/sys/unix"
)

func TestGetNextEthName(t *testing.T) {
	tests := []struct {
		linkNames []string
		expected  string
	}{
		{[]string{}, "eth0"},
		{[]string{"lo"}, "eth0"},
		{[]string{"lo", "eth0"}, "eth1"},
		{[]string{"lo", "eth0", "eth1"}, "eth2"},
		{[]string{"lo", "eth0", "eth2"}, "eth1"},
		{[]string{"lo", "eth1", "eth2"}, "eth0"},
		{[]string{"lo", "eth0", "eth1", "eth2"}, "eth3"},
		{[]string{"lo", "eth0", "eth1", "eth3"}, "eth2"},
	}

	for _, test := range tests {
		// copy the variable to avoid closure capture issue
		currentTest := test
		t.Run(currentTest.expected, func(t *testing.T) {
			result := GetNextEthName(currentTest.linkNames)
			if result != currentTest.expected {
				t.Errorf("GetNextEthName(%v) = %s; expected %s", currentTest.linkNames, result, currentTest.expected)
			}
		})
	}
}

func TestPeerCredentials(t *testing.T) {
	socketPath := filepath.Join(t.TempDir(), "peercred.sock")

	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("Failed to listen on %s: %v", socketPath, err)
	}
	defer listener.Close()

	acceptedCh := make(chan net.Conn, 1)
	acceptErrCh := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			acceptErrCh <- err
			return
		}
		acceptedCh <- conn
	}()

	clientConn, err := net.Dial("unix", socketPath)
	if err != nil {
		t.Fatalf("Failed to dial %s: %v", socketPath, err)
	}
	defer clientConn.Close()

	var serverConn net.Conn
	select {
	case serverConn = <-acceptedCh:
	case err := <-acceptErrCh:
		t.Fatalf("Failed to accept connection: %v", err)
	}
	defer serverConn.Close()

	cred, err := PeerCredentials(serverConn)
	if err != nil {
		t.Fatalf("PeerCredentials() returned error: %v", err)
	}

	if int(cred.Pid) != os.Getpid() {
		t.Errorf("PeerCredentials().Pid = %d; want %d", cred.Pid, os.Getpid())
	}
	if int(cred.Uid) != os.Getuid() {
		t.Errorf("PeerCredentials().Uid = %d; want %d", cred.Uid, os.Getuid())
	}
}

func TestTranslateContainerNSPath(t *testing.T) {
	wantPath := fmt.Sprintf("/proc/%d/ns/net", os.Getpid())
	wantInode, err := GetNsInode(wantPath)
	if err != nil {
		t.Fatalf("GetNsInode(%s) failed: %v", wantPath, err)
	}

	gotPath, err := TranslateContainerNSPath(os.Getpid(), wantPath)
	if err != nil {
		t.Fatalf("Failed to translate %s: %v", wantPath, err)
	}

	// The returned path is not required to be identical to wantPath -
	// GetContainerNSPath may resolve it via any of the process's threads
	// (/proc/<pid>/task/<tid>/ns/net), not just the main one - but it must
	// still name the same namespace.
	gotInode, err := GetNsInode(gotPath)
	if err != nil {
		t.Fatalf("GetNsInode(%s) failed: %v", gotPath, err)
	}
	if gotInode != wantInode {
		t.Errorf("TranslateContainerNSPath(%s) = %s (inode %d); want namespace inode %d", wantPath, gotPath, gotInode, wantInode)
	}
}

// holdMainThreadHostage locks many goroutines to distinct OS threads and
// keeps whichever one happens to land on the process's main thread
// (tid == pid) blocked until the returned func is called. Which OS thread
// the Go runtime hands a freshly spawned, locked goroutine is not something
// callers can control directly - especially inside a test binary, which
// already has other scheduling activity underway - so this races enough of
// them (proportional to GOMAXPROCS, with margin) that one is overwhelmingly
// likely to get the main thread.
func holdMainThreadHostage(pid int) (release func()) {
	var found atomic.Bool
	anchorRelease := make(chan struct{})
	var wg sync.WaitGroup
	n := runtime.GOMAXPROCS(0)*4 + 8
	for range n {
		wg.Go(func() {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			if unix.Gettid() == pid && found.CompareAndSwap(false, true) {
				<-anchorRelease
			}
		})
	}
	// Give the goroutines above a moment to actually be scheduled across
	// distinct OS threads before anything else runs.
	time.Sleep(50 * time.Millisecond)
	return func() {
		close(anchorRelease)
		wg.Wait()
	}
}

// TestGetContainerNSPathFindsNamespaceOnWorkerThread reproduces the
// intermittent "failed to find matching process netns for inode" failures
// seen in production under load (e.g. several tenants restarting
// concurrently). Our RPC clients (Plugin.Setup/Teardown) enter the target
// namespace via containernetworking/plugins/pkg/ns's WithNetNSPath, whose
// Do() always performs the actual setns() call - and runs any code invoked
// from inside it, including our Connect/Disconnect RPC call - on a freshly
// spawned goroutine locked to its own OS thread, never the caller's
// original (main) thread. /proc/<pid>/ns/net only ever reflects the main
// thread, so checking just that path can miss a namespace that is
// genuinely, currently set on a different thread of the same process.
func TestGetContainerNSPathFindsNamespaceOnWorkerThread(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root/CAP_SYS_ADMIN to create a network namespace")
	}

	// Hold the process's main OS thread (tid == pid) hostage so the
	// goroutines spawned below cannot land on it. Without this, Go's
	// scheduler is free to run them on that same, otherwise-idle main
	// thread (there being nothing else competing for it), which would
	// make even the buggy /proc/<pid>/ns/net check pass by accident - not
	// because it correctly finds the namespace on the thread that holds
	// it, but because the "main thread" it happens to inspect is,
	// coincidentally, the very thread that moved. A single decoy
	// goroutine is not reliable here - which OS thread the Go runtime
	// hands it is not under our control, especially inside a test binary
	// with other scheduling activity already underway - so this races
	// many of them and keeps whichever one actually lands on tid == pid.
	releaseHostage := holdMainThreadHostage(os.Getpid())
	defer releaseHostage()

	// Unshare a brand new network namespace on a dedicated, long-lived,
	// locked OS thread that is neither this test's main thread nor the
	// worker thread WithNetNSPath will later spawn to enter it - so the
	// main thread's namespace is provably different from the one we're
	// about to look up.
	altNSPath := make(chan string, 1)
	altNSErr := make(chan error, 1)
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
			altNSErr <- err
			return
		}
		altNSPath <- fmt.Sprintf("/proc/%d/task/%d/ns/net", os.Getpid(), unix.Gettid())
		<-release // hold this thread in the new namespace until the test is done
	}()

	var nsPath string
	select {
	case err := <-altNSErr:
		t.Skipf("failed to unshare a new network namespace (CAP_SYS_ADMIN?): %v", err)
	case nsPath = <-altNSPath:
	}
	defer func() {
		close(release)
		<-done
	}()

	inode, err := GetNsInode(nsPath)
	if err != nil {
		t.Fatalf("GetNsInode(%s) failed: %v", nsPath, err)
	}

	var foundPath string
	var innerErr error
	err = ns.WithNetNSPath(nsPath, func(_ ns.NetNS) error {
		// This mimics exactly how Plugin.Setup/Teardown enter the target
		// namespace in production: the lookup happens from inside
		// WithNetNSPath's callback, on the goroutine/thread Do() spawned
		// and setns'd - never the test's own main thread.
		foundPath, innerErr = GetContainerNSPath(os.Getpid(), inode)
		return nil
	})
	if err != nil {
		t.Fatalf("WithNetNSPath failed: %v", err)
	}
	if innerErr != nil {
		t.Fatalf("GetContainerNSPath(os.Getpid(), %d) failed: %v -- checking only "+
			"/proc/<pid>/ns/net (the main thread) misses the namespace that "+
			"WithNetNSPath actually set on its own worker thread", inode, innerErr)
	}
	if foundPath == "" {
		t.Fatal("GetContainerNSPath returned no error but an empty path")
	}
}
