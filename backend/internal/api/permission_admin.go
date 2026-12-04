package api

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/chainwise/backend/internal/contract"
	"github.com/chainwise/backend/internal/middleware"
	"github.com/chainwise/backend/internal/model"
)

// ==================== 链上权限写入 ====================
//
// 读路径（checkAccess / getUserInfo）早就走 eth_call 了；这里补的是写路径：
// 管理员在网关上新增/更新某个地址的链上权限，真正发一笔 registerUser 交易。
//
// 两条硬约束：
//  1. 只有管理员能调（角色取自 token 的 claims，不取请求体）；
//  2. 没配签名器时返回 503，绝不返回"成功"——链上没改却说改好了，
//     会让后续所有权限判断都建立在错误的前提上。

// RegisterPermissionUser 在链上注册一个地址的角色与最高密级（仅管理员）。
func (h *Handler) RegisterPermissionUser(c *gin.Context) {
	claims, ok := middleware.IdentityFromGin(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, model.Error(401, "unauthorized"))
		return
	}
	if claims.Role != "管理员" {
		c.JSON(http.StatusForbidden, model.Error(403, "only 管理员 can register on-chain permissions"))
		return
	}

	var req struct {
		Address   string `json:"address" binding:"required"`
		Role      int    `json:"role"`
		DataLevel int    `json:"data_level"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, model.Error(400, "invalid request"))
		return
	}

	// 枚举校验放在网关侧：合约虽然也会拒绝，但一次无效广播要等出块，
	// 能在本地拦掉的错误就不该浪费一笔失败的交易。
	if req.Role <= int(model.RoleNone) || req.Role > int(model.RoleAdmin) {
		c.JSON(http.StatusBadRequest, model.Error(400, "role must be within 1..4"))
		return
	}
	if req.DataLevel < int(model.LevelPublic) || req.DataLevel > int(model.LevelTopSecret) {
		c.JSON(http.StatusBadRequest, model.Error(400, "data_level must be within 0..4"))
		return
	}

	err := h.accessCtrlClient.RegisterUser(req.Address, model.UserRole(req.Role), model.DataLevel(req.DataLevel))
	switch {
	case err == nil:
		// 写成功后再读一次，把链上真实状态返回给调用方：
		// 回显请求参数只能证明"我发了个请求"，读回才能证明"链上确实变了"。
		perm, rerr := h.accessCtrlClient.GetUserInfo(req.Address)
		if rerr != nil {
			c.JSON(http.StatusOK, model.Success(gin.H{
				"address": req.Address,
				"written": true,
				"note":    "交易已上链，但回读失败：" + rerr.Error(),
			}))
			return
		}
		c.JSON(http.StatusOK, model.Success(perm))
	case errors.Is(err, contract.ErrSignerUnavailable):
		c.JSON(http.StatusServiceUnavailable, model.Error(503, "write signer unavailable: "+err.Error()))
	case errors.Is(err, contract.ErrChainUnavailable):
		c.JSON(http.StatusServiceUnavailable, model.Error(503, err.Error()))
	default:
		// 剩下的是合约 revert（如地址已注册、非 owner 调用）：这是链上的明确拒绝。
		c.JSON(http.StatusBadGateway, model.Error(502, "on-chain registerUser failed: "+err.Error()))
	}
}
