package agent

import (
	"context"
	"io"
	"net"
	"strconv"
	"testing"
	"time"

	pb "github.com/open-beagle/awecloud-signaling-server/pkg/proto"
)

func TestTunnelProxyManagerProxyDirectForwardingAndGuard(t *testing.T) {
	// 启动本地回显后端模拟远端 Agent ProxyManager 监听端口
	backend, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen backend: %v", err)
	}
	defer backend.Close()
	_, backendPortStr, _ := net.SplitHostPort(backend.Addr().String())
	backendPort, _ := strconv.Atoi(backendPortStr)

	go func() {
		for {
			c, err := backend.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	// 找一个空闲本地监听端口
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("probe local port: %v", err)
	}
	_, localPortStr, _ := net.SplitHostPort(probe.Addr().String())
	localPort, _ := strconv.Atoi(localPortStr)
	probe.Close()

	mgr := NewTunnelProxyManager("home-qnap-docker", nil, context.Background())
	mgr.SetListenHost("127.0.0.1")
	defer mgr.Stop()

	res := &pb.ContainerServiceResource{
		ResourceId:  "proxy:11111111-1111-1111-1111-111111111111",
		ServiceName: "qnap-web",
		Namespace:   "proxy",
		AgentName:   "home-qnap-docker",
		AgentIp:     "127.0.0.1",
		PortNumber:  int32(backendPort),
		LocalPort:   int32(localPort),
		Protocol:    "TCP",
	}
	mgr.SyncTunnelProxies([]*pb.ContainerServiceResource{res})

	// 1. 验证正常转发
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(localPort)), 2*time.Second)
	if err != nil {
		t.Fatalf("dial local tunnel port: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Write([]byte("hello-qnap")); err != nil {
		t.Fatalf("write: %v", err)
	}
	buf := make([]byte, 10)
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(buf) != "hello-qnap" {
		t.Fatalf("expected echo 'hello-qnap', got %q", string(buf))
	}

	// 2. 验证违规端口直连守卫
	if _, err := mgr.dialTarget(context.Background(), "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(backendPort+1)), res); err == nil {
		t.Fatalf("expected direct dial violation error for mismatched proxy port")
	}
}
