package platform

// Q04 传输层身份：从 mTLS 对端证书提取调用方身份与角色，供各服务方法级
// 授权核验（08契约 §1：核心按方法、站点、调用服务和设备分组核验访问范围）。
// 约定：证书 Subject.CommonName 为调用方服务身份（principal），第一个
// OrganizationalUnit 为业务角色（wms/map/robot/periph/lua/core）。
// 明文（未配置证书）连接没有对端身份：兼容既有部署放行，生产强制 TLS 后
// 所有调用方必然携带证书身份，角色矩阵才生效。

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// PeerIdentity 从 gRPC 对端证书提取 (principal, role)；无证书（明文）返回空。
func PeerIdentity(ctx context.Context) (principal, role string, ok bool) {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return "", "", false
	}
	ai, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || len(ai.State.PeerCertificates) == 0 {
		return "", "", false
	}
	cert := ai.State.PeerCertificates[0]
	principal = cert.Subject.CommonName
	if len(cert.Subject.OrganizationalUnit) > 0 {
		role = cert.Subject.OrganizationalUnit[0]
	}
	return principal, role, true
}

// PeerRole 返回对端证书声明的角色；无证书返回空串。
func PeerRole(ctx context.Context) string {
	_, role, _ := PeerIdentity(ctx)
	return role
}

// CheckPeerRole 校验调用方角色：明文（无证书身份）放行兼容既有部署与测试；
// 有证书身份但角色不在允许集合时返回权限拒绝（方法级角色矩阵）。
func CheckPeerRole(ctx context.Context, allowed ...string) error {
	_, role, ok := PeerIdentity(ctx)
	if !ok || role == "" {
		return nil // 明文兼容：无对端身份不做角色核验
	}
	for _, a := range allowed {
		if a == role {
			return nil
		}
	}
	return status.Error(codes.PermissionDenied,
		"ROLE_ACCESS_DENIED: 调用方角色 "+role+" 不允许该方法")
}

// TLSEnforced 判断是否强制 TLS：RCS_TLS_REQUIRE=1 时未配置证书即启动报错，
// 保证生产私网所有调用方身份可验证（Q04 生产强制模式）。
func TLSEnforced(getenv func(string) string) bool {
	return getenv("RCS_TLS_REQUIRE") == "1"
}
