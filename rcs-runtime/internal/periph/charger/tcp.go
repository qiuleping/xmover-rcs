package charger

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

// errNotConnected 表示 TCP 连接尚未建立或已断开，控制帧未写出。
var errNotConnected = errors.New("充电桩 TCP 连接未建立")

// reconnectBackoff 是 TCP 断连后的重连退避间隔。
const reconnectBackoff = 500 * time.Millisecond

// tcpClient 按 profile 轮询充电桩状态：每 PollInterval 发送 8 字节查询帧，
// 按完整 17 字节状态帧读取（支持拆包/粘包与控制回显干扰），断连后退避重连。
type tcpClient struct {
	addr     string
	interval time.Duration
	timeout  time.Duration
	ingest   ingestFunc
	stop     chan struct{}
	done     chan struct{}

	mu   sync.Mutex
	conn net.Conn
}

// startTCP 建立 TCP 轮询客户端并启动连接循环；连接本身异步建立，断连自动重连。
func startTCP(cfg Config, ingest ingestFunc) (*tcpClient, error) {
	addr := cfg.Endpoint.Address()
	if _, err := net.ResolveTCPAddr("tcp", addr); err != nil {
		return nil, fmt.Errorf("充电桩 %s 设备端地址解析失败: %w", cfg.DeviceID, err)
	}
	c := &tcpClient{
		addr:     addr,
		interval: cfg.PollInterval,
		timeout:  cfg.IOTimeout,
		ingest:   ingest,
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}
	go c.run()
	return c, nil
}

// run 维护连接：连接成功后立即查询一次（恢复后取得全量快照），断开则退避重连。
func (c *tcpClient) run() {
	defer close(c.done)
	for {
		select {
		case <-c.stop:
			return
		default:
		}
		conn, err := net.DialTimeout("tcp", c.addr, c.timeout)
		if err != nil {
			if !c.sleep() {
				return
			}
			continue
		}
		c.setConn(conn)
		c.poll(conn)
		c.setConn(nil)
		_ = conn.Close()
		if !c.sleep() {
			return
		}
	}
}

// sleep 退避等待；被关闭时返回 false。
func (c *tcpClient) sleep() bool {
	timer := time.NewTimer(reconnectBackoff)
	defer timer.Stop()
	select {
	case <-c.stop:
		return false
	case <-timer.C:
		return true
	}
}

// poll 在单条连接上串行查询：写查询帧、读一条合法状态帧、上报后再等待间隔。
func (c *tcpClient) poll(conn net.Conn) {
	query, err := EncodeCommand(CommandQuery)
	if err != nil {
		return
	}
	for {
		select {
		case <-c.stop:
			return
		default:
		}
		_ = conn.SetWriteDeadline(time.Now().Add(c.timeout))
		if _, err := conn.Write(query); err != nil {
			return
		}
		frame, err := readStatusFrame(conn, c.timeout)
		if err != nil {
			return
		}
		c.ingest(frame, c.addr, time.Now())
		timer := time.NewTimer(c.interval)
		select {
		case <-c.stop:
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// setConn 记录当前连接（供控制帧发送）。
func (c *tcpClient) setConn(conn net.Conn) {
	c.mu.Lock()
	c.conn = conn
	c.mu.Unlock()
}

// SendControl 在当前连接上写出控制帧；未连接时明确报错（不伪造成功）。
func (c *tcpClient) SendControl(ctx context.Context, frame []byte) error {
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn == nil {
		return errNotConnected
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(c.timeout)
	}
	_ = conn.SetWriteDeadline(deadline)
	_, err := conn.Write(frame)
	return err
}

// Close 停止轮询并断开连接。
func (c *tcpClient) Close() error {
	select {
	case <-c.stop:
	default:
		close(c.stop)
	}
	c.mu.Lock()
	conn := c.conn
	c.conn = nil
	c.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
	<-c.done
	return nil
}

// readStatusFrame 读取一条合法 17 字节状态帧：逐字节累积，窗口非法时前移一位重新
// 同步，因此 TCP 粘包、拆包与厂商控制回显都不会被误认成状态（24 §4.1）。
// 只看连接读超时，不解释任何回显内容。
func readStatusFrame(conn net.Conn, timeout time.Duration) ([]byte, error) {
	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	buf := make([]byte, 0, FrameLenStatus)
	one := make([]byte, 1)
	for {
		if _, err := io.ReadFull(conn, one); err != nil {
			return nil, err
		}
		buf = append(buf, one[0])
		if len(buf) < FrameLenStatus {
			continue
		}
		if _, err := DecodeStatus(buf); err != nil {
			buf = buf[1:] // 窗口不合法：丢弃首字节继续找帧边界。
			continue
		}
		out := make([]byte, FrameLenStatus)
		copy(out, buf)
		return out, nil
	}
}
