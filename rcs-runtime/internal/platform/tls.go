package platform

// D17 站点私网双向 TLS（mTLS）：为各服务 gRPC 服务端与客户端加载证书配置。
// 约定：RCS_TLS_* 全部未配置时兼容明文（既有部署不中断）；部分配置属于配置
// 错误，启动即报错；配置齐备时校验对端证书（服务端 RequireAndVerifyClientCert，
// 客户端携带本服务证书并校验服务端）。证书与私钥路径、CA 均为 PEM 文件。
//
// 服务端配置：RCS_TLS_CA（信任的对端 CA）、RCS_TLS_CERT/RCS_TLS_KEY（本服务证书）。
// 客户端配置：RCS_TLS_CA、RCS_TLS_CLIENT_CERT/RCS_TLS_CLIENT_KEY（调用方身份），
// RCS_TLS_SERVER_NAME 可选（缺省用拨号目标 authority 校验服务端主机名）。

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
)

// ServerTLSOption 返回 gRPC 服务端 TLS 凭据选项：未配置返回 nil（明文兼容），
// 配置错误返回启动错误；RCS_TLS_REQUIRE=1 强制模式下未配置证书同样启动报错
// （Q04 生产私网强制可验证身份）。
func ServerTLSOption(getenv func(string) string) (grpc.ServerOption, error) {
	cfg, err := loadTLSEnv(getenv, "RCS_TLS_CA", "RCS_TLS_CERT", "RCS_TLS_KEY")
	if err != nil {
		return nil, err
	}
	if cfg == nil {
		if TLSEnforced(getenv) {
			return nil, errors.New("TLS 强制模式：RCS_TLS_CA/RCS_TLS_CERT/RCS_TLS_KEY 必须配置")
		}
		return nil, nil
	}
	tlsCfg, err := serverTLSConfig(cfg)
	if err != nil {
		return nil, err
	}
	return grpc.Creds(credentials.NewTLS(tlsCfg)), nil
}

// ClientTLSOption 返回 gRPC 客户端安全凭据选项：未配置返回明文选项（兼容），
// 配置错误返回启动错误；RCS_TLS_REQUIRE=1 强制模式下未配置证书同样启动报错。
func ClientTLSOption(getenv func(string) string) (grpc.DialOption, error) {
	cfg, err := loadTLSEnv(getenv, "RCS_TLS_CA",
		"RCS_TLS_CLIENT_CERT", "RCS_TLS_CLIENT_KEY")
	if err != nil {
		return nil, err
	}
	if cfg == nil {
		if TLSEnforced(getenv) {
			return nil, errors.New("TLS 强制模式：RCS_TLS_CA/RCS_TLS_CLIENT_CERT/RCS_TLS_CLIENT_KEY 必须配置")
		}
		return grpc.WithTransportCredentials(insecure.NewCredentials()), nil
	}
	tlsCfg, err := clientTLSConfig(cfg)
	if err != nil {
		return nil, err
	}
	return grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)), nil
}

// tlsEnv 是一次 mTLS 配置的三元组（CA 与证书私钥路径、可选服务端名）。
type tlsEnv struct {
	caPath     string
	certPath   string
	keyPath    string
	serverName string
}

// loadTLSEnv 读取证书配置：全部为空返回 nil（明文）；部分为空返回配置错误。
func loadTLSEnv(getenv func(string) string, caKey, certKey, keyKey string) (*tlsEnv, error) {
	ca := getenv(caKey)
	cert := getenv(certKey)
	key := getenv(keyKey)
	if ca == "" && cert == "" && key == "" {
		return nil, nil // 未配置：明文兼容
	}
	if ca == "" || cert == "" || key == "" {
		return nil, fmt.Errorf("TLS 配置不完整：%s/%s/%s 必须同时配置（全部不配置则用明文）",
			caKey, certKey, keyKey)
	}
	return &tlsEnv{caPath: ca, certPath: cert, keyPath: key,
		serverName: getenv("RCS_TLS_SERVER_NAME")}, nil
}

// serverTLSConfig 构造服务端双向 TLS 配置：校验对端证书（站点私网服务身份）。
func serverTLSConfig(env *tlsEnv) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(env.certPath, env.keyPath)
	if err != nil {
		return nil, fmt.Errorf("加载服务端证书: %w", err)
	}
	pool, err := loadCAPool(env.caPath)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		ClientCAs:    pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		MinVersion:   tls.VersionTLS12,
	}, nil
}

// clientTLSConfig 构造客户端双向 TLS 配置：携带调用方证书并校验服务端证书。
func clientTLSConfig(env *tlsEnv) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(env.certPath, env.keyPath)
	if err != nil {
		return nil, fmt.Errorf("加载客户端证书: %w", err)
	}
	pool, err := loadCAPool(env.caPath)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		RootCAs:      pool,
		ServerName:   env.serverName, // 空时用拨号目标 authority 校验
		MinVersion:   tls.VersionTLS12,
	}, nil
}

// loadCAPool 读取 PEM CA 证书构建信任池。
func loadCAPool(caPath string) (*x509.CertPool, error) {
	pem, err := os.ReadFile(caPath)
	if err != nil {
		return nil, fmt.Errorf("读取 CA 证书: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, errors.New("CA 证书解析失败（非合法 PEM）")
	}
	return pool, nil
}
