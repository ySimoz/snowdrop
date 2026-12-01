package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tailscale.com/ipn/ipnstate"
)

func TestSetDownloadDir(t *testing.T) {
	d1 := t.TempDir()
	d2 := filepath.Join(t.TempDir(), "custom-downloads")

	eng, err := NewEngine(&EngineConfig{
		DataDir:     t.TempDir(),
		DownloadDir: d1,
		DeviceName:  "TestMac",
	})
	if err != nil {
		t.Fatalf("NewEngine failed: %v", err)
	}

	if err := eng.SetDownloadDir(""); err == nil {
		t.Fatal("expected error for empty download dir")
	}

	if err := eng.SetDownloadDir(d2); err != nil {
		t.Fatalf("SetDownloadDir failed: %v", err)
	}

	if got := eng.transfers.downloadDir(); got != d2 {
		t.Fatalf("expected transfer manager downloadDir %q, got %q", d2, got)
	}
	if _, err := os.Stat(d2); err != nil {
		t.Fatalf("expected directory %q to be created: %v", d2, err)
	}
}

func TestSetApprovalConfigConcurrent(t *testing.T) {
	eng, err := NewEngine(&EngineConfig{
		DataDir:           t.TempDir(),
		DownloadDir:       t.TempDir(),
		DeviceName:        "TestMac",
		RequireApproval:   true,
		AutoAcceptTrusted: true,
	})
	if err != nil {
		t.Fatalf("NewEngine failed: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func(v bool) {
			defer wg.Done()
			eng.SetApprovalConfig(v, !v)
		}(i%2 == 0)
		go func() {
			defer wg.Done()
			_, _ = eng.transfers.approvalConfig()
			_ = eng.transfers.downloadDir()
		}()
	}
	wg.Wait()
}

func TestStopAndWait(t *testing.T) {
	var (
		mu         sync.Mutex
		lastStatus int
		lastMsg    string
	)
	eng, err := NewEngine(&EngineConfig{
		DataDir:     t.TempDir(),
		DownloadDir: t.TempDir(),
		DeviceName:  "TestMac",
		OnStatusChange: func(status int, message string) {
			mu.Lock()
			lastStatus = status
			lastMsg = message
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewEngine failed: %v", err)
	}

	eng.wg.Add(1)
	go func() {
		defer eng.wg.Done()
		<-eng.ctx.Done()
		time.Sleep(40 * time.Millisecond)
	}()

	start := time.Now()
	eng.StopAndWait(2 * time.Second)
	elapsed := time.Since(start)
	if elapsed < 35*time.Millisecond {
		t.Fatalf("StopAndWait returned before worker finished (%v)", elapsed)
	}

	mu.Lock()
	defer mu.Unlock()
	if lastStatus != StatusDisconnected || lastMsg != "stopped" {
		t.Fatalf("expected StatusDisconnected/'stopped', got %d/%q", lastStatus, lastMsg)
	}
}

func TestSendFileNotStartedNotifiesComplete(t *testing.T) {
	var (
		mu      sync.Mutex
		gotID   string
		gotOK   = true
		gotErr  string
	)
	eng, err := NewEngine(&EngineConfig{
		DataDir:     t.TempDir(),
		DownloadDir: t.TempDir(),
		DeviceName:  "TestMac",
		OnTransferComplete: func(transferID string, success bool, errorMsg string) {
			mu.Lock()
			gotID = transferID
			gotOK = success
			gotErr = errorMsg
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewEngine failed: %v", err)
	}

	if err := eng.SendFile("127.0.0.1", "/tmp/nonexistent", "tx-unstarted"); err == nil {
		t.Fatal("expected SendFile error when tsServer is nil")
	}

	mu.Lock()
	defer mu.Unlock()
	if gotID != "tx-unstarted" || gotOK || gotErr == "" {
		t.Fatalf("expected failure completion callback for tx-unstarted, got id=%q ok=%v err=%q", gotID, gotOK, gotErr)
	}
}

func TestApprovalDismissedOnSenderCancel(t *testing.T) {
	dismissed := make(chan struct {
		id     string
		reason string
	}, 1)

	cfg := &EngineConfig{
		DeviceName:      "Receiver",
		DataDir:         t.TempDir(),
		DownloadDir:     t.TempDir(),
		RequireApproval: true,
		OnIncomingApproval: func(transferID, senderNodeID, senderName, fileName string, sizeBytes int64) {
		},
		OnApprovalDismissed: func(transferID, reason string) {
			dismissed <- struct {
				id     string
				reason string
			}{transferID, reason}
		},
	}

	tm := NewTransferManager(cfg)
	server := httptest.NewServer(tm.Router("receiver-node"))
	defer server.Close()

	payload := []byte("hello")
	sum := sha256.Sum256(payload)
	reqCtx, cancel := context.WithCancel(context.Background())

	req, _ := http.NewRequestWithContext(reqCtx, http.MethodPost, server.URL+"/v1/transfer/request", nil)
	req.Header.Set(HeaderTransferID, "tx-dismiss-1")
	req.Header.Set(HeaderFileName, "hello.txt")
	req.Header.Set(HeaderFileSize, strconv.Itoa(len(payload)))
	req.Header.Set(HeaderFileSHA256, hex.EncodeToString(sum[:]))
	req.Header.Set(HeaderSenderName, "Sender")

	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	_, _ = server.Client().Do(req)

	select {
	case ev := <-dismissed:
		if ev.id != "tx-dismiss-1" || ev.reason != "sender_disconnected" {
			t.Fatalf("unexpected dismissal event: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnApprovalDismissed")
	}

	// Silence unused bytes import if needed
	_ = bytes.NewReader(payload)
}

func TestZeroByteBatchAcceptedAndExpiredEntriesPruned(t *testing.T) {
	dlDir := t.TempDir()
	cfg := &EngineConfig{
		DeviceName:  "Receiver",
		DataDir:     t.TempDir(),
		DownloadDir: dlDir,
	}
	tm := NewTransferManager(cfg)
	server := httptest.NewServer(tm.Router("receiver-node"))
	defer server.Close()

	// Seed expired pending and batch entries and verify pruneExpiredLocked removes them.
	tm.mu.Lock()
	tm.pending["stale-pending"] = &TransferRequest{TransferID: "stale-pending", CreatedAt: time.Now().Add(-20 * time.Minute)}
	tm.batches["stale-batch"] = &BatchSession{CreatedAt: time.Now().Add(-20 * time.Minute)}
	tm.mu.Unlock()

	emptyHash := sha256.Sum256(nil)
	err := tm.SendBatch(
		context.Background(),
		server.Client(),
		"127.0.0.1",
		server.Listener.Addr().(*net.TCPAddr).Port,
		"zero-batch-1",
		[]BatchSendSource{
			{
				FileID:   "f-1",
				FileName: "empty.txt",
				FileSize: 0,
				SHA256:   hex.EncodeToString(emptyHash[:]),
				Reader:   bytes.NewReader(nil),
			},
		},
	)
	if err != nil {
		t.Fatalf("expected 0-byte batch to succeed, got: %v", err)
	}

	tm.mu.RLock()
	_, hasStalePending := tm.pending["stale-pending"]
	_, hasStaleBatch := tm.batches["stale-batch"]
	tm.mu.RUnlock()
	if hasStalePending || hasStaleBatch {
		t.Fatalf("expected stale entries pruned, pending=%v batch=%v", hasStalePending, hasStaleBatch)
	}

	saved, err := os.ReadFile(filepath.Join(dlDir, "empty.txt"))
	if err != nil || len(saved) != 0 {
		t.Fatalf("expected 0-byte file on disk, got err=%v len=%d", err, len(saved))
	}
}

func TestProgressThrottleEmitsEdgesAndLimitsRate(t *testing.T) {
	pt := progressThrottle{interval: 100 * time.Millisecond}
	base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	if !pt.shouldEmit(base, 1024, 10_000) {
		t.Fatal("expected first chunk to emit")
	}
	if pt.shouldEmit(base.Add(20*time.Millisecond), 2048, 10_000) {
		t.Fatal("expected intermediate chunk within interval to be suppressed")
	}
	if !pt.shouldEmit(base.Add(110*time.Millisecond), 4096, 10_000) {
		t.Fatal("expected chunk after interval to emit")
	}
	if !pt.shouldEmit(base.Add(120*time.Millisecond), 10_000, 10_000) {
		t.Fatal("expected completion chunk to emit immediately")
	}
}

func TestPeerConnectionInfo(t *testing.T) {
	cases := []struct {
		name     string
		peer     *ipnstate.PeerStatus
		wantType string
		wantRel  string
	}{
		{
			name:     "offline",
			peer:     &ipnstate.PeerStatus{Online: false, CurAddr: "192.168.1.5:41641", Relay: "fra"},
			wantType: "",
			wantRel:  "",
		},
		{
			name:     "direct",
			peer:     &ipnstate.PeerStatus{Online: true, Active: true, CurAddr: "192.168.1.5:41641", Relay: "fra"},
			wantType: "direct",
			wantRel:  "",
		},
		{
			name:     "peer_relay",
			peer:     &ipnstate.PeerStatus{Online: true, Active: true, PeerRelay: "1.2.3.4:40000:1", Relay: "fra"},
			wantType: "relay",
			wantRel:  "peer",
		},
		{
			name:     "derp_relay_active",
			peer:     &ipnstate.PeerStatus{Online: true, Active: true, Relay: "fra"},
			wantType: "relay",
			wantRel:  "fra",
		},
		{
			name:     "idle_online",
			peer:     &ipnstate.PeerStatus{Online: true, Active: false, Relay: "fra"},
			wantType: "",
			wantRel:  "",
		},
	}

	for _, tc := range cases {
		gotType, gotRel := peerConnectionInfo(tc.peer)
		if gotType != tc.wantType || gotRel != tc.wantRel {
			t.Fatalf("%s: expected (%q, %q), got (%q, %q)", tc.name, tc.wantType, tc.wantRel, gotType, gotRel)
		}
	}
}

func TestBatchTransferReusesConnectionAndFlushesBufferedWrites(t *testing.T) {
	dlDir := t.TempDir()
	var (
		batchHits  atomic.Int32
		singleHits atomic.Int32
		newConns   atomic.Int32
	)
	cfg := &EngineConfig{
		DeviceName:      "Receiver",
		DataDir:         t.TempDir(),
		DownloadDir:     dlDir,
		RequireApproval: false,
		OnBatchProgress: func(string, int, int, string, int64, int64, int64, int64) {
			batchHits.Add(1)
		},
		OnProgress: func(string, int64, int64) {
			singleHits.Add(1)
		},
	}

	tm := NewTransferManager(cfg)
	server := httptest.NewUnstartedServer(tm.Router("receiver-node"))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	server.Start()
	defer server.Close()

	makePayload := func(size int, seed byte) ([]byte, string) {
		buf := bytes.Repeat([]byte{seed}, size)
		sum := sha256.Sum256(buf)
		return buf, hex.EncodeToString(sum[:])
	}
	p1, h1 := makePayload(2*1024*1024+13, 'A')
	p2, h2 := makePayload(1*1024*1024+7, 'B')

	senderTM := NewTransferManager(&EngineConfig{DeviceName: "Sender"})
	err := senderTM.SendBatch(
		context.Background(),
		server.Client(),
		"127.0.0.1",
		server.Listener.Addr().(*net.TCPAddr).Port,
		"batch-keepalive-1",
		[]BatchSendSource{
			{FileID: "f-1", FileName: "one.bin", FileSize: int64(len(p1)), SHA256: h1, Reader: bytes.NewReader(p1)},
			{FileID: "f-2", FileName: "two.bin", FileSize: int64(len(p2)), SHA256: h2, Reader: bytes.NewReader(p2)},
		},
	)
	if err != nil {
		t.Fatalf("SendBatch failed: %v", err)
	}

	if newConns.Load() != 1 {
		t.Fatalf("expected 1 reused TCP connection across batch request + streams, got %d", newConns.Load())
	}
	if batchHits.Load() == 0 {
		t.Fatal("expected OnBatchProgress calls")
	}
	if singleHits.Load() != 0 {
		t.Fatalf("expected OnProgress to not double-fire when OnBatchProgress is set, got %d", singleHits.Load())
	}

	got1, err := os.ReadFile(filepath.Join(dlDir, "one.bin"))
	if err != nil || !bytes.Equal(got1, p1) {
		t.Fatalf("one.bin mismatch: err=%v len=%d", err, len(got1))
	}
	got2, err := os.ReadFile(filepath.Join(dlDir, "two.bin"))
	if err != nil || !bytes.Equal(got2, p2) {
		t.Fatalf("two.bin mismatch: err=%v len=%d", err, len(got2))
	}
}

func TestParallelSingleFileTransferSuccess(t *testing.T) {
	dlDir := t.TempDir()
	var (
		progressHits atomic.Int32
		completeHits atomic.Int32
		newConns     atomic.Int32
		mu           sync.Mutex
		completedOK  bool
		completedMsg string
	)
	cfg := &EngineConfig{
		DeviceName:      "Receiver",
		DataDir:         t.TempDir(),
		DownloadDir:     dlDir,
		RequireApproval: false,
		OnProgress: func(string, int64, int64) {
			progressHits.Add(1)
		},
		OnTransferComplete: func(_ string, ok bool, msg string) {
			completeHits.Add(1)
			mu.Lock()
			completedOK = ok
			completedMsg = msg
			mu.Unlock()
		},
	}

	tm := NewTransferManager(cfg)
	server := httptest.NewUnstartedServer(tm.Router("receiver-node"))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	server.Start()
	defer server.Close()

	size := 5*1024*1024 + 123
	payload := make([]byte, size)
	for i := range payload {
		payload[i] = byte((i*31 + 7) & 0xff)
	}
	srcPath := filepath.Join(t.TempDir(), "video-5mb.mp4")
	if err := os.WriteFile(srcPath, payload, 0600); err != nil {
		t.Fatal(err)
	}

	client := &http.Client{
		Transport: &http.Transport{MaxIdleConnsPerHost: 8, DisableCompression: true},
	}
	defer client.CloseIdleConnections()

	senderTM := NewTransferManager(&EngineConfig{DeviceName: "Sender"})
	port := server.Listener.Addr().(*net.TCPAddr).Port
	if err := senderTM.SendFile(context.Background(), client, "127.0.0.1", port, srcPath, "tx-par-1"); err != nil {
		t.Fatalf("SendFile parallel failed: %v", err)
	}

	mu.Lock()
	ok, msg := completedOK, completedMsg
	mu.Unlock()
	if !ok || completeHits.Load() != 1 {
		t.Fatalf("expected 1 successful completion, got hits=%d ok=%v msg=%q", completeHits.Load(), ok, msg)
	}
	if progressHits.Load() == 0 {
		t.Fatal("expected progress callbacks")
	}
	if newConns.Load() < 2 {
		t.Fatalf("expected multiple concurrent connections for parallel transfer, got %d", newConns.Load())
	}

	got, err := os.ReadFile(filepath.Join(dlDir, "video-5mb.mp4"))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("received parallel file mismatch: err=%v len=%d", err, len(got))
	}
}

func TestParallelBatchTransferSuccess(t *testing.T) {
	dlDir := t.TempDir()
	var (
		completeHits atomic.Int32
		filesDone    atomic.Int32
	)
	cfg := &EngineConfig{
		DeviceName:      "Receiver",
		DataDir:         t.TempDir(),
		DownloadDir:     dlDir,
		RequireApproval: false,
		OnBatchFileReceived: func(string, int, int, string, string) {
			filesDone.Add(1)
		},
		OnTransferComplete: func(_ string, ok bool, _ string) {
			if ok {
				completeHits.Add(1)
			}
		},
	}

	tm := NewTransferManager(cfg)
	server := httptest.NewServer(tm.Router("receiver-node"))
	defer server.Close()

	makePayload := func(size int, seed byte) ([]byte, string) {
		buf := bytes.Repeat([]byte{seed}, size)
		sum := sha256.Sum256(buf)
		return buf, hex.EncodeToString(sum[:])
	}
	bigBuf, bigHash := makePayload(5*1024*1024+17, 'P')
	smallBuf, smallHash := makePayload(1024, 'S')

	client := &http.Client{
		Transport: &http.Transport{MaxIdleConnsPerHost: 8, DisableCompression: true},
	}
	defer client.CloseIdleConnections()

	senderTM := NewTransferManager(&EngineConfig{DeviceName: "Sender"})
	port := server.Listener.Addr().(*net.TCPAddr).Port
	err := senderTM.SendBatch(
		context.Background(),
		client,
		"127.0.0.1",
		port,
		"batch-par-1",
		[]BatchSendSource{
			{FileID: "f-big", FileName: "big.bin", FileSize: int64(len(bigBuf)), SHA256: bigHash, Reader: bytes.NewReader(bigBuf)},
			{FileID: "f-small", FileName: "small.bin", FileSize: int64(len(smallBuf)), SHA256: smallHash, Reader: bytes.NewReader(smallBuf)},
		},
	)
	if err != nil {
		t.Fatalf("SendBatch parallel failed: %v", err)
	}
	if completeHits.Load() != 1 || filesDone.Load() != 2 {
		t.Fatalf("expected 1 batch completion and 2 files received, got complete=%d files=%d", completeHits.Load(), filesDone.Load())
	}

	gotBig, err := os.ReadFile(filepath.Join(dlDir, "big.bin"))
	if err != nil || !bytes.Equal(gotBig, bigBuf) {
		t.Fatalf("big.bin mismatch: err=%v len=%d", err, len(gotBig))
	}
	gotSmall, err := os.ReadFile(filepath.Join(dlDir, "small.bin"))
	if err != nil || !bytes.Equal(gotSmall, smallBuf) {
		t.Fatalf("small.bin mismatch: err=%v len=%d", err, len(gotSmall))
	}
}

func TestParallelHashMismatchCleansUpPartFile(t *testing.T) {
	dlDir := t.TempDir()
	var (
		failHits atomic.Int32
		okHits   atomic.Int32
	)
	cfg := &EngineConfig{
		DeviceName:      "Receiver",
		DataDir:         t.TempDir(),
		DownloadDir:     dlDir,
		RequireApproval: false,
		OnTransferComplete: func(_ string, ok bool, _ string) {
			if ok {
				okHits.Add(1)
			} else {
				failHits.Add(1)
			}
		},
	}

	tm := NewTransferManager(cfg)
	server := httptest.NewServer(tm.Router("receiver-node"))
	defer server.Close()

	payload := bytes.Repeat([]byte{'X'}, 5*1024*1024)
	badHash := "0000000000000000000000000000000000000000000000000000000000000000"

	client := &http.Client{
		Transport: &http.Transport{MaxIdleConnsPerHost: 8, DisableCompression: true},
	}
	defer client.CloseIdleConnections()

	senderTM := NewTransferManager(&EngineConfig{DeviceName: "Sender"})
	port := server.Listener.Addr().(*net.TCPAddr).Port
	err := senderTM.SendStream(
		context.Background(),
		client,
		"127.0.0.1",
		port,
		bytes.NewReader(payload),
		"corrupt-big.bin",
		int64(len(payload)),
		badHash,
		"tx-par-badhash",
	)
	if err == nil {
		t.Fatal("expected hash mismatch error")
	}
	if failHits.Load() != 1 || okHits.Load() != 0 {
		t.Fatalf("expected 1 failure callback and 0 ok, got fail=%d ok=%d", failHits.Load(), okHits.Load())
	}
	entries, _ := os.ReadDir(dlDir)
	if len(entries) != 0 {
		t.Fatalf("expected 0 leftover files in download dir, found %d", len(entries))
	}
}

func TestParallelFallbackWhenPeerDoesNotAdvertiseSupport(t *testing.T) {
	dlDir := t.TempDir()
	tm := NewTransferManager(&EngineConfig{
		DeviceName:      "LegacyReceiver",
		DataDir:         t.TempDir(),
		DownloadDir:     dlDir,
		RequireApproval: false,
	})
	baseHandler := tm.Router("legacy-receiver")
	stripParallel := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/transfer/chunk" || r.URL.Path == "/v1/transfer/commit" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		rw := &headerFilterWriter{ResponseWriter: w, stripHeader: HeaderParallelSupported}
		baseHandler.ServeHTTP(rw, r)
	})
	server := httptest.NewServer(stripParallel)
	defer server.Close()

	payload := bytes.Repeat([]byte{'L'}, 5*1024*1024+9)
	sum := sha256.Sum256(payload)
	hashHex := hex.EncodeToString(sum[:])

	senderTM := NewTransferManager(&EngineConfig{DeviceName: "Sender"})
	port := server.Listener.Addr().(*net.TCPAddr).Port
	err := senderTM.SendStream(
		context.Background(),
		server.Client(),
		"127.0.0.1",
		port,
		bytes.NewReader(payload),
		"legacy.bin",
		int64(len(payload)),
		hashHex,
		"tx-fallback-1",
	)
	if err != nil {
		t.Fatalf("expected single-stream fallback to succeed, got %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dlDir, "legacy.bin"))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("fallback file mismatch: err=%v len=%d", err, len(got))
	}
}

type headerFilterWriter struct {
	http.ResponseWriter
	stripHeader string
}

func (w *headerFilterWriter) WriteHeader(statusCode int) {
	w.Header().Del(w.stripHeader)
	w.ResponseWriter.WriteHeader(statusCode)
}
