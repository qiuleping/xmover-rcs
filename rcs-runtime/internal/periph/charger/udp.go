package charger

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"
)

// ingestFunc 是一条已通过来源校验的原始状态帧入口（驱动侧再解码并计数丢弃）。
type ingestFunc func(frame []byte, source string, at time.Time)

// udpListener 接收充电桩主动上报的状态报文，并按配置的来源白名单逐包隔离：
// 数据报边界即一条报文，过短/过长/错 CRC/错地址功能的报文由驱动侧丢弃且不刷新状态。
type udpListener struct {
	conn   *net.UDPConn
	target *net.UDPAddr
	source []Endpoint // 已解析的上报来源白名单（IP + 可选端口）
	ingest ingestFunc

	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup
}

// startUDP 建立 UDP 监听并启动接收循环；来源白名单解析失败时拒绝启用（零网络写）。
func startUDP(cfg Config, ingest ingestFunc) (*udpListener, error) {
	if cfg.Listen == nil {
		return nil, fmt.Errorf("充电桩 %s 缺少 UDP 监听配置", cfg.DeviceID)
	}
	local := &net.UDPAddr{IP: net.ParseIP(cfg.Listen.Host), Port: cfg.Listen.Port}
	if local.IP == nil {
		resolved, err := net.ResolveUDPAddr("udp", net.JoinHostPort(cfg.Listen.Host,
			strconv.Itoa(cfg.Listen.Port)))
		if err != nil {
			return nil, fmt.Errorf("充电桩 %s UDP 监听地址解析失败: %w", cfg.DeviceID, err)
		}
		local = resolved
	}
	target, err := net.ResolveUDPAddr("udp", cfg.Endpoint.Address())
	if err != nil {
		return nil, fmt.Errorf("充电桩 %s 设备端地址解析失败: %w", cfg.DeviceID, err)
	}
	sources, err := resolveSources(cfg)
	if err != nil {
		return nil, err
	}
	conn, err := net.ListenUDP("udp", local)
	if err != nil {
		return nil, fmt.Errorf("充电桩 %s UDP 监听失败: %w", cfg.DeviceID, err)
	}
	l := &udpListener{conn: conn, target: target, source: sources, ingest: ingest}
	l.wg.Add(1)
	go l.readLoop()
	return l, nil
}

// resolveSources 把来源白名单解析成 IP+端口；解析失败或解析后重复都拒绝启用，
// 保证同一台桩的上报来源唯一可归属（24 §4.1）。
func resolveSources(cfg Config) ([]Endpoint, error) {
	out := make([]Endpoint, 0, len(cfg.Listen.AllowedSources))
	seen := make(map[string]struct{}, len(cfg.Listen.AllowedSources))
	for _, src := range cfg.Listen.AllowedSources {
		host := src.Host
		ips := []string{}
		if ip := net.ParseIP(host); ip != nil {
			ips = append(ips, ip.String())
		} else {
			addrs, err := net.LookupIP(host)
			if err != nil || len(addrs) == 0 {
				return nil, fmt.Errorf("充电桩 %s 上报来源 %s 无法解析", cfg.DeviceID, host)
			}
			for _, addr := range addrs {
				ips = append(ips, addr.String())
			}
		}
		for _, ip := range ips {
			ep := Endpoint{Host: ip, Port: src.Port}
			if _, dup := seen[ep.Address()]; dup {
				return nil, fmt.Errorf("充电桩 %s 上报来源 %s 解析后重复，拒绝启用",
					cfg.DeviceID, ep.Address())
			}
			seen[ep.Address()] = struct{}{}
			out = append(out, ep)
		}
	}
	return out, nil
}

// readLoop 逐数据报读取；未知来源直接丢弃，不做任何状态更新。
func (l *udpListener) readLoop() {
	defer l.wg.Done()
	buf := make([]byte, 2048)
	for {
		n, addr, err := l.conn.ReadFromUDP(buf)
		if err != nil {
			return // 连接已关闭或 socket 错误：退出循环，由 Close 收尾。
		}
		if !l.allowed(addr) {
			continue
		}
		frame := make([]byte, n)
		copy(frame, buf[:n])
		l.ingest(frame, addr.String(), time.Now())
	}
}

// allowed 判断上报来源是否在白名单内；端口为 0 时只校验主机（现场确认端口后再收紧）。
func (l *udpListener) allowed(addr *net.UDPAddr) bool {
	for _, src := range l.source {
		if src.Host != addr.IP.String() {
			continue
		}
		if src.Port == 0 || src.Port == addr.Port {
			return true
		}
	}
	return false
}

// SendControl 向配置的设备端地址发送控制帧（与接收共用同一 socket，便于桩回包归口）。
func (l *udpListener) SendControl(ctx context.Context, frame []byte) error {
	if deadline, ok := ctx.Deadline(); ok {
		_ = l.conn.SetWriteDeadline(deadline)
	}
	_, err := l.conn.WriteToUDP(frame, l.target)
	return err
}

// Close 关闭 UDP socket 并等待接收循环退出。
func (l *udpListener) Close() error {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil
	}
	l.closed = true
	l.mu.Unlock()
	err := l.conn.Close()
	l.wg.Wait()
	return err
}
