package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/chainwise/backend/internal/model"
)

// ==================== 用户权限的缓存预加载 ====================
//
// 权限缓存不能只做"读时回填"：那样每个账号的第一次调用都要打一次链上，
// 冷启动阶段的命中率是 0，缓存也就失去了意义。这里在启动时把已知账号的权限
// 一次性写入 Redis，之后由 TTL/2 的定时任务续期（见 cmd/server/main.go），
// 读路径才有"预加载 → 命中 → 回源"三段。

// demoAddrPrefix 是演示账号派生地址的域分隔前缀。
//
// 真实部署里地址由链上身份（钱包地址）给出，不需要派生；演示环境没有钱包，
// 用"用户名 → 确定性地址"把两条链路（缓存键、合约调用参数）统一到同一个值上，
// 否则缓存写在一个键下、合约查另一个地址，永远对不上。
const demoAddrPrefix = "chainwise.demo.addr.v1:"

// userAddrFor 把账号名映射成一个确定性的 20 字节地址。
func userAddrFor(username string) string {
	if username == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(demoAddrPrefix + username))
	return "0x" + hex.EncodeToString(sum[:20])
}

// roleEnumFromName 把演示角色名映射成与合约枚举一致的 UserRole。
//
// 映射必须走 roleRank 这张唯一的表：另写一份 switch 就会和权限校验漂移，
// 出现"缓存里是经理、判定时按柜员"这种最难查的错。
func roleEnumFromName(name string) model.UserRole {
	switch roleRank[name] {
	case 4:
		return model.RoleAdmin
	case 3:
		return model.RoleManager
	case 2:
		return model.RoleOperator
	case 1:
		return model.RoleAuditor
	default:
		return model.RoleNone
	}
}

// permissionOf 把一个演示账号转换成链上权限结构。
func permissionOf(u *demoUser) *model.UserPermission {
	return &model.UserPermission{
		Address:        userAddrFor(u.Username),
		Role:           roleEnumFromName(u.Role),
		MaxAccessLevel: model.DataLevel(levelRank(u.DataLevel)),
		Active:         true,
	}
}

// WarmPermissionCache 把已知账号的权限预加载进 Redis，返回写入条数。
//
// Redis 不可用（cacheClient 为 nil）时返回 (0, nil)：这是降级而不是错误，
// 主链路本来就不依赖缓存。写入失败则返回错误，让调用方打 WARN——
// 预加载失败却不报，正是"缓存看着有、其实全是空"的来源。
func (h *Handler) WarmPermissionCache(ctx context.Context) (int, error) {
	if h.cacheClient == nil {
		return 0, nil
	}

	count := 0
	for _, u := range demoUsers.list() {
		perm := permissionOf(u)
		if err := h.cacheClient.SetUserPermission(ctx, perm.Address, perm); err != nil {
			return count, fmt.Errorf("warm permission cache for %s failed: %w", u.Username, err)
		}
		count++
	}
	return count, nil
}
