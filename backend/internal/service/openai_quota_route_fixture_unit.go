//go:build unit

package service

import "testing"

// SetQuotaReferralClientForTest 仅给路由单测自己的额度实例注入内存邀请桩。
// 保留该实例已经绑定的局部运行时，不发布进程级运行时，不改变生产依赖。
func SetQuotaReferralClientForTest(t testing.TB, quota *OpenAIQuotaService, client OpenAIReferralClient) {
	t.Helper()
	if quota == nil || quota.officialEgress == nil || client == nil || quota.referralClient != nil {
		t.Fatal("需要已绑定局部运行时且尚未设置邀请客户端的额度测试实例")
	}
	quota.referralClient = client
	t.Cleanup(func() { quota.referralClient = nil })
}
