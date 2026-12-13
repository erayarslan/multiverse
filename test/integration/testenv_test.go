package integration

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erayarslan/multiverse/internal/multipass"
	"github.com/erayarslan/multiverse/internal/units"
	multipasspb "github.com/erayarslan/multiverse/proto/multipass"
	goSsh "golang.org/x/crypto/ssh"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type testPKI struct {
	Dir            string
	CACertPath     string
	ServerCert     string
	ServerKey      string
	ServerOnlyCert string
	ServerOnlyKey  string
	ClientCert     string
	ClientKey      string
}

func generateTestPKI(t *testing.T, dnsNames []string, ips []net.IP) *testPKI {
	t.Helper()
	dir := t.TempDir()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}

	caCertPath := filepath.Join(dir, "ca.pem")
	writePEM(t, caCertPath, "CERTIFICATE", caDER)

	issue := func(name string, serial int64, usages []x509.ExtKeyUsage, addSANs bool) (string, string) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatalf("generate key %s: %v", name, err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: name},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  usages,
		}
		if addSANs {
			tmpl.DNSNames = dnsNames
			tmpl.IPAddresses = ips
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
		if err != nil {
			t.Fatalf("create cert %s: %v", name, err)
		}
		keyDER, err := x509.MarshalECPrivateKey(key)
		if err != nil {
			t.Fatalf("marshal key %s: %v", name, err)
		}
		certPath := filepath.Join(dir, name+".pem")
		keyPath := filepath.Join(dir, name+"_key.pem")
		writePEM(t, certPath, "CERTIFICATE", der)
		writePEM(t, keyPath, "EC PRIVATE KEY", keyDER)
		return certPath, keyPath
	}

	srvCert, srvKey := issue("server", 2, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}, true)
	srvOnlyCert, srvOnlyKey := issue("server-only", 3, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, true)
	cliCert, cliKey := issue("client", 4, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, false)

	return &testPKI{
		Dir:            dir,
		CACertPath:     caCertPath,
		ServerCert:     srvCert,
		ServerKey:      srvKey,
		ServerOnlyCert: srvOnlyCert,
		ServerOnlyKey:  srvOnlyKey,
		ClientCert:     cliCert,
		ClientKey:      cliKey,
	}
}

func writePEM(t *testing.T, path, blockType string, der []byte) {
	t.Helper()
	data := pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der})
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write PEM %s: %v", path, err)
	}
}

type recordedResize struct {
	Width  int
	Height int
}

type recordedPty struct {
	Term   string
	Width  int
	Height int
}

type mockSSHServer struct {
	listener       net.Listener
	clientPrivPEM  []byte
	host           string
	port           int
	activeSessions atomic.Int32
	ptyCount       atomic.Int32
	ptyCh          chan recordedPty
	resizeCh       chan recordedResize
	done           chan struct{}
	wg             sync.WaitGroup
}

func startMockSSHServer(t *testing.T) *mockSSHServer {
	t.Helper()

	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ssh host key: %v", err)
	}
	hostSigner, err := goSsh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatalf("ssh host signer: %v", err)
	}

	clientPub, clientPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ssh client key: %v", err)
	}
	clientSSHPub, err := goSsh.NewPublicKey(clientPub)
	if err != nil {
		t.Fatalf("ssh client pub: %v", err)
	}
	privBlock, err := goSsh.MarshalPrivateKey(clientPriv, "")
	if err != nil {
		t.Fatalf("marshal ssh client priv key: %v", err)
	}
	clientPrivPEM := pem.EncodeToMemory(privBlock)

	cfg := &goSsh.ServerConfig{
		PublicKeyCallback: func(_ goSsh.ConnMetadata, key goSsh.PublicKey) (*goSsh.Permissions, error) {
			if string(key.Marshal()) == string(clientSSHPub.Marshal()) {
				return &goSsh.Permissions{}, nil
			}
			return nil, errors.New("unauthorized public key")
		},
	}
	cfg.AddHostKey(hostSigner)

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ssh: %v", err)
	}

	tcpAddr := lis.Addr().(*net.TCPAddr)
	s := &mockSSHServer{
		listener:      lis,
		clientPrivPEM: clientPrivPEM,
		host:          tcpAddr.IP.String(),
		port:          tcpAddr.Port,
		ptyCh:         make(chan recordedPty, 16),
		resizeCh:      make(chan recordedResize, 256),
		done:          make(chan struct{}),
	}

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			rawConn, err := lis.Accept()
			if err != nil {
				return
			}
			s.wg.Add(1)
			go func(c net.Conn) {
				defer s.wg.Done()
				s.handleConn(c, cfg)
			}(rawConn)
		}
	}()

	t.Cleanup(func() {
		close(s.done)
		_ = lis.Close()
		s.wg.Wait()
	})

	return s
}

func (s *mockSSHServer) handleConn(rawConn net.Conn, cfg *goSsh.ServerConfig) {
	defer func() { _ = rawConn.Close() }()

	sshConn, chans, reqs, err := goSsh.NewServerConn(rawConn, cfg)
	if err != nil {
		return
	}
	defer func() { _ = sshConn.Close() }()

	go goSsh.DiscardRequests(reqs)

	for newChan := range chans {
		if newChan.ChannelType() != "session" {
			_ = newChan.Reject(goSsh.UnknownChannelType, "unknown channel type")
			continue
		}
		ch, requests, err := newChan.Accept()
		if err != nil {
			return
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.handleSession(ch, requests)
		}()
	}
}

func (s *mockSSHServer) handleSession(ch goSsh.Channel, requests <-chan *goSsh.Request) {
	s.activeSessions.Add(1)
	defer s.activeSessions.Add(-1)
	defer func() { _ = ch.Close() }()

	shellStarted := make(chan struct{})
	var once sync.Once

	go func() {
		for req := range requests {
			switch req.Type {
			case "pty-req":
				s.ptyCount.Add(1)
				term, w, h := parsePtyReq(req.Payload)
				select {
				case s.ptyCh <- recordedPty{Term: term, Width: w, Height: h}:
				default:
				}
				_ = req.Reply(true, nil)
			case "window-change":
				w, h := parseWindowChange(req.Payload)
				select {
				case s.resizeCh <- recordedResize{Width: w, Height: h}:
				default:
				}
				_ = req.Reply(true, nil)
			case "shell":
				_ = req.Reply(true, nil)
				once.Do(func() { close(shellStarted) })
			default:
				_ = req.Reply(false, nil)
			}
		}
	}()

	select {
	case <-shellStarted:
	case <-s.done:
		return
	}

	reader := bufio.NewReaderSize(ch, 128*1024)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			if errors.Is(err, io.EOF) {
				s.sendExitStatus(ch, 0)
			}
			return
		}
		cmd := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(cmd, "echo "):
			_, _ = io.WriteString(ch, strings.TrimPrefix(cmd, "echo ")+"\n")
		case strings.HasPrefix(cmd, "err "):
			_, _ = io.WriteString(ch.Stderr(), strings.TrimPrefix(cmd, "err ")+"\n")
		case strings.HasPrefix(cmd, "len "):
			payload := strings.TrimPrefix(cmd, "len ")
			_, _ = fmt.Fprintf(ch, "LEN=%d\n", len(payload))
		case strings.HasPrefix(cmd, "exit "):
			code, _ := strconv.Atoi(strings.TrimPrefix(cmd, "exit "))
			s.sendExitStatus(ch, uint32(code))
			return
		case strings.HasPrefix(cmd, "burst-exit "):
			code, _ := strconv.Atoi(strings.TrimPrefix(cmd, "burst-exit "))
			_, _ = io.WriteString(ch, "trailing-output-before-exit\n")
			s.sendExitStatus(ch, uint32(code))
			return
		case cmd == "hang":
			_, _ = io.WriteString(ch, "HANGING\n")
			// Wait until the SSH channel closes from client disconnect.
			_, _ = io.Copy(io.Discard, reader)
			return
		}
	}
}

func (s *mockSSHServer) sendExitStatus(ch goSsh.Channel, code uint32) {
	payload := make([]byte, 4)
	binary.BigEndian.PutUint32(payload, code)
	_, _ = ch.SendRequest("exit-status", false, payload)
}

func parsePtyReq(payload []byte) (string, int, int) {
	if len(payload) < 4 {
		return "", 0, 0
	}
	termLen := int(binary.BigEndian.Uint32(payload[:4]))
	if len(payload) < 4+termLen+8 {
		return "", 0, 0
	}
	term := string(payload[4 : 4+termLen])
	offset := 4 + termLen
	w := int(binary.BigEndian.Uint32(payload[offset : offset+4]))
	h := int(binary.BigEndian.Uint32(payload[offset+4 : offset+8]))
	return term, w, h
}

func parseWindowChange(payload []byte) (int, int) {
	if len(payload) < 8 {
		return 0, 0
	}
	w := int(binary.BigEndian.Uint32(payload[:4]))
	h := int(binary.BigEndian.Uint32(payload[4:8]))
	return w, h
}

type mockVM struct {
	Name        string
	Status      multipasspb.InstanceStatus_Status
	Ipv4        []string
	Release     string
	OS          string
	CPUCount    string
	Load        string
	MemUsage    string
	MemTotal    string
	DiskUsage   string
	DiskTotal   string
	SSHHost     string
	SSHPort     int32
	SSHUser     string
	SSHPrivKey  string
	SSHOverride bool
}

type mockMultipassDaemon struct {
	multipasspb.UnimplementedRpcServer
	pki                    *testPKI
	sshServer              *mockSSHServer
	grpcServer             *grpc.Server
	listener               net.Listener
	mu                     sync.Mutex
	vms                    map[string]*mockVM
	infoDelay              time.Duration
	launchFailAfterProgres bool
	launchRequirePassword  bool
	launchProgressCount    atomic.Int32
	lastLaunchReq          *multipasspb.LaunchRequest
}

func startMockMultipassDaemon(t *testing.T, sshSrv *mockSSHServer, initialVMs ...*mockVM) *mockMultipassDaemon {
	t.Helper()

	pki := generateTestPKI(t, []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")})
	serverCert, err := tls.LoadX509KeyPair(pki.ServerCert, pki.ServerKey)
	if err != nil {
		t.Fatalf("load mock multipass server keypair: %v", err)
	}
	caBytes, err := os.ReadFile(pki.CACertPath)
	if err != nil {
		t.Fatalf("read mock multipass CA: %v", err)
	}
	caPool := x509.NewCertPool()
	caPool.AppendCertsFromPEM(caBytes)

	creds := credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{serverCert},
		ClientCAs:    caPool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		MinVersion:   tls.VersionTLS12,
	})

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock multipass: %v", err)
	}

	d := &mockMultipassDaemon{
		pki:        pki,
		sshServer:  sshSrv,
		grpcServer: grpc.NewServer(grpc.Creds(creds)),
		listener:   lis,
		vms:        make(map[string]*mockVM),
	}
	for _, vm := range initialVMs {
		d.vms[vm.Name] = vm
	}

	multipasspb.RegisterRpcServer(d.grpcServer, d)
	go func() {
		_ = d.grpcServer.Serve(lis)
	}()

	t.Cleanup(func() {
		d.grpcServer.Stop()
	})

	return d
}

func (d *mockMultipassDaemon) ClientConfig() multipass.ClientConfig {
	return multipass.ClientConfig{
		Target:       d.listener.Addr().String(),
		CertFile:     d.pki.ClientCert,
		KeyFile:      d.pki.ClientKey,
		RootCertFile: d.pki.CACertPath,
	}
}

func (d *mockMultipassDaemon) Ping(_ context.Context, _ *multipasspb.PingRequest) (*multipasspb.PingReply, error) {
	return &multipasspb.PingReply{}, nil
}

func (d *mockMultipassDaemon) DaemonInfo(stream grpc.BidiStreamingServer[multipasspb.DaemonInfoRequest, multipasspb.DaemonInfoReply]) error {
	if _, err := stream.Recv(); err != nil {
		return err
	}
	if err := stream.Send(&multipasspb.DaemonInfoReply{LogLine: "collecting daemon info"}); err != nil {
		return err
	}
	return stream.Send(&multipasspb.DaemonInfoReply{
		AvailableSpace: 100 * 1024 * 1024 * 1024,
		Cpus:           16,
		Memory:         32 * 1024 * 1024 * 1024,
	})
}

func (d *mockMultipassDaemon) List(stream grpc.BidiStreamingServer[multipasspb.ListRequest, multipasspb.ListReply]) error {
	if _, err := stream.Recv(); err != nil {
		return err
	}
	// Simulate Multipass sending a log line before the actual list payload.
	if err := stream.Send(&multipasspb.ListReply{LogLine: "listing instances"}); err != nil {
		return err
	}

	d.mu.Lock()
	items := make([]*multipasspb.ListVMInstance, 0, len(d.vms))
	for _, vm := range d.vms {
		items = append(items, &multipasspb.ListVMInstance{
			Name:           vm.Name,
			InstanceStatus: &multipasspb.InstanceStatus{Status: vm.Status},
			Ipv4:           append([]string(nil), vm.Ipv4...),
			CurrentRelease: vm.Release,
			Os:             vm.OS,
		})
	}
	d.mu.Unlock()

	return stream.Send(&multipasspb.ListReply{
		ListContents: &multipasspb.ListReply_InstanceList{
			InstanceList: &multipasspb.InstancesList{Instances: items},
		},
	})
}

func formatMultipassHumanSize(raw, fallback string) string {
	val := strings.TrimSpace(raw)
	if val == "" {
		return fallback
	}
	b, err := units.ParseByteSize(val)
	if err != nil || b == 0 {
		return fallback
	}
	switch {
	case b >= units.GiB && b%units.GiB == 0:
		return fmt.Sprintf("%dGiB", b/units.GiB)
	case b >= units.MiB && b%units.MiB == 0:
		return fmt.Sprintf("%dMiB", b/units.MiB)
	case b >= units.KiB && b%units.KiB == 0:
		return fmt.Sprintf("%dKiB", b/units.KiB)
	default:
		return fmt.Sprintf("%dB", b)
	}
}

func (d *mockMultipassDaemon) Get(stream grpc.BidiStreamingServer[multipasspb.GetRequest, multipasspb.GetReply]) error {
	req, err := stream.Recv()
	if err != nil {
		return err
	}

	key := req.GetKey()
	if !strings.HasPrefix(key, "local.") {
		return status.Errorf(codes.InvalidArgument, "unrecognized setting %q", key)
	}
	rest := strings.TrimPrefix(key, "local.")
	dot := strings.LastIndex(rest, ".")
	if dot <= 0 || dot >= len(rest)-1 {
		return status.Errorf(codes.InvalidArgument, "unrecognized setting %q", key)
	}
	name, prop := rest[:dot], rest[dot+1:]

	d.mu.Lock()
	vm, ok := d.vms[name]
	d.mu.Unlock()
	if !ok {
		return status.Errorf(codes.InvalidArgument, "no such instance %q", name)
	}

	var value string
	switch prop {
	case "cpus":
		value = strings.TrimSpace(vm.CPUCount)
		if value == "" {
			value = "1"
		}
	case "memory":
		value = formatMultipassHumanSize(vm.MemTotal, "1GiB")
	case "disk":
		value = formatMultipassHumanSize(vm.DiskTotal, "5GiB")
	default:
		return status.Errorf(codes.InvalidArgument, "unrecognized setting %q", key)
	}

	return stream.Send(&multipasspb.GetReply{Value: value})
}

func (d *mockMultipassDaemon) Info(stream grpc.BidiStreamingServer[multipasspb.InfoRequest, multipasspb.InfoReply]) error {
	req, err := stream.Recv()
	if err != nil {
		return err
	}

	d.mu.Lock()
	delay := d.infoDelay
	d.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-stream.Context().Done():
			return stream.Context().Err()
		}
	}

	if err := stream.Send(&multipasspb.InfoReply{LogLine: "gathering instance info"}); err != nil {
		return err
	}

	d.mu.Lock()
	details := make([]*multipasspb.DetailedInfoItem, 0, len(d.vms))
	for _, vm := range d.vms {
		// Mirror real Multipass v1.17.2 daemon.cpp: runtime fields (including cpu_count,
		// memory_total, disk_total) are only populated when !no_runtime_information and VM is Running.
		includeRuntime := !req.GetNoRuntimeInformation() && vm.Status == multipasspb.InstanceStatus_RUNNING
		instDetails := &multipasspb.InstanceDetails{
			Id:                "id-" + vm.Name,
			ImageRelease:      vm.Release,
			CurrentRelease:    vm.Release,
			Os:                vm.OS,
			Ipv4:              append([]string(nil), vm.Ipv4...),
			CreationTimestamp: timestamppb.Now(),
		}
		item := &multipasspb.DetailedInfoItem{
			Name:           vm.Name,
			InstanceStatus: &multipasspb.InstanceStatus{Status: vm.Status},
			ExtraInfo: &multipasspb.DetailedInfoItem_InstanceInfo{
				InstanceInfo: instDetails,
			},
		}
		if includeRuntime {
			item.MemoryTotal = vm.MemTotal
			item.DiskTotal = vm.DiskTotal
			item.CpuCount = vm.CPUCount
			instDetails.Load = vm.Load
			instDetails.MemoryUsage = vm.MemUsage
			instDetails.DiskUsage = vm.DiskUsage
		}
		details = append(details, item)
	}
	d.mu.Unlock()

	return stream.Send(&multipasspb.InfoReply{Details: details})
}

func (d *mockMultipassDaemon) Launch(stream grpc.BidiStreamingServer[multipasspb.LaunchRequest, multipasspb.LaunchReply]) error {
	req, err := stream.Recv()
	if err != nil {
		return err
	}

	d.mu.Lock()
	d.lastLaunchReq = req
	failAfter := d.launchFailAfterProgres
	needPass := d.launchRequirePassword
	d.mu.Unlock()

	progressSteps := []struct {
		pType multipasspb.LaunchProgress_ProgressType
		pct   string
	}{
		{multipasspb.LaunchProgress_IMAGE, "25"},
		{multipasspb.LaunchProgress_EXTRACT, "60"},
		{multipasspb.LaunchProgress_VERIFY, "90"},
		{multipasspb.LaunchProgress_WAITING, "100"},
	}

	for _, step := range progressSteps {
		d.launchProgressCount.Add(1)
		if err := stream.Send(&multipasspb.LaunchReply{
			CreateOneof: &multipasspb.LaunchReply_LaunchProgress{
				LaunchProgress: &multipasspb.LaunchProgress{
					Type:            step.pType,
					PercentComplete: step.pct,
				},
			},
			LogLine: fmt.Sprintf("progress %s %s%%", step.pType.String(), step.pct),
		}); err != nil {
			return err
		}
	}

	if needPass {
		return stream.Send(&multipasspb.LaunchReply{PasswordRequested: true})
	}
	if failAfter {
		return status.Error(codes.Internal, "simulated launch failure after progress")
	}

	name := req.GetInstanceName()
	if name == "" {
		name = "auto-generated-vm"
	}

	cores := req.GetNumCores()
	if cores <= 0 {
		cores = 1
	}
	memTotal := "1073741824"
	if req.GetMemSize() != "" {
		if b, parseErr := units.ParseByteSize(req.GetMemSize()); parseErr == nil && b > 0 {
			memTotal = strconv.FormatUint(b, 10)
		}
	}
	diskTotal := "5368709120"
	if req.GetDiskSpace() != "" {
		if b, parseErr := units.ParseByteSize(req.GetDiskSpace()); parseErr == nil && b > 0 {
			diskTotal = strconv.FormatUint(b, 10)
		}
	}

	d.mu.Lock()
	d.vms[name] = &mockVM{
		Name:      name,
		Status:    multipasspb.InstanceStatus_RUNNING,
		Ipv4:      []string{"10.42.0.50"},
		Release:   "24.04 LTS",
		OS:        "Ubuntu",
		CPUCount:  strconv.Itoa(int(cores)),
		Load:      "0.01 0.02 0.03",
		MemUsage:  "268435456",
		MemTotal:  memTotal,
		DiskUsage: "1073741824",
		DiskTotal: diskTotal,
	}
	d.mu.Unlock()

	return stream.Send(&multipasspb.LaunchReply{
		CreateOneof: &multipasspb.LaunchReply_VmInstanceName{
			VmInstanceName: name,
		},
	})
}

func (d *mockMultipassDaemon) SshInfo(stream grpc.BidiStreamingServer[multipasspb.SSHInfoRequest, multipasspb.SSHInfoReply]) error {
	req, err := stream.Recv()
	if err != nil {
		return err
	}

	if err := stream.Send(&multipasspb.SSHInfoReply{LogLine: "fetching ssh info"}); err != nil {
		return err
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	infoMap := make(map[string]*multipasspb.SSHInfo)
	for _, name := range req.GetInstanceName() {
		vm, ok := d.vms[name]
		if !ok {
			continue
		}
		if vm.SSHOverride {
			infoMap[name] = &multipasspb.SSHInfo{
				Host:          vm.SSHHost,
				Port:          vm.SSHPort,
				Username:      vm.SSHUser,
				PrivKeyBase64: vm.SSHPrivKey,
			}
			continue
		}
		if d.sshServer != nil {
			infoMap[name] = &multipasspb.SSHInfo{
				Host:          d.sshServer.host,
				Port:          int32(d.sshServer.port),
				Username:      "ubuntu",
				PrivKeyBase64: string(d.sshServer.clientPrivPEM),
			}
		}
	}

	return stream.Send(&multipasspb.SSHInfoReply{SshInfo: infoMap})
}
