package api

import (
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/bcrypt"

	"github.com/chainwise/backend/internal/model"
)

// ==================== 业务后台 CRUD（用户 / 角色 / 数据分级） ====================
//
// 契约来源：frontend/src/api/admin.js
//
//	GET/POST       /api/users
//	GET/PUT/DELETE /api/users/:id
//	GET            /api/roles
//	GET            /api/data-levels
//
// 现状说明：链上三大合约客户端（internal/contract）目前仍是桩实现，尚无真实的
// FISCO BCOS Go-SDK 调用，因此用户与权限数据先由本文件的内存存储承载，保证前端
// 业务后台可完整联调（增删改查闭环）。待合约客户端接入后，应将下列方法替换为
// 链上调用（registerUser / updateRole / updateAccessLevel / deactivateUser），
// 内存存储仅保留为缓存或直接移除。

// demoUser 是业务后台用户视图，字段与前端 mock/data.js 的 mockUsers() 保持一致。
// 注意：响应中永远不返回密码字段。
type demoUser struct {
	ID        int    `json:"id"`
	Username  string `json:"username"`
	Role      string `json:"role"`
	DataLevel string `json:"dataLevel"`

	// passwordHash 是 bcrypt 哈希，永不出现在响应里。
	// 字段刻意不导出：encoding/json 天然跳过未导出字段，从结构上杜绝口令泄露，
	// 而不是依赖某人记得给字段加 `json:"-"`。
	passwordHash string
}

// bcryptCost 是 bcrypt 的计算强度。
//
// cost 10 在普通机器上约 60ms：足以把离线爆破的单次尝试成本抬高几个数量级，
// 又不会让登录明显变慢。调高到 12 需要重新评估登录接口的 P99。
const bcryptCost = 10

// demoSeedUsers 是内置演示账号的元数据（用户名 / 角色 / 密级）。
//
// 口令既不写在源码里，也不写进仓库的配置文件里：passwordHash 由 SeedDemoPassword
// 在启动时按 demo.password（或一次性随机口令）写入。因此公开仓库中既没有明文口令，
// 也不存在"拿去就能登录"的固定哈希。
var demoSeedUsers = []demoUser{
	{ID: 1, Username: "admin", Role: "管理员", DataLevel: "L4"},
	{ID: 2, Username: "risk_01", Role: "风控审核员", DataLevel: "L3"},
	{ID: 3, Username: "teller_01", Role: "普通柜员", DataLevel: "L2"},
}

// demoPasswordHash 是当前演示口令的哈希，由 SeedDemoPassword 设置。
//
// 为空表示尚未设置口令：此时所有演示账号都无法登录（verifyPassword 对空哈希直接判失败），
// 这比"默认口令可用"安全——忘记配置的后果是登不上，而不是被默认口令登进去。
var demoPasswordHash string

// SeedDemoPassword 用给定口令重置全部内置演示账号的登录口令。
//
// 由启动流程调用（cmd/server/main.go）：配置了 demo.password 就用配置值，否则生成
// 一次性随机口令并打印到启动日志。口令为空表示禁用演示账号登录。
//
// 只在启动与测试初始化阶段调用，因此不加锁；运行期不再修改这个变量。
func SeedDemoPassword(password string) error {
	hash, err := hashPassword(password)
	if err != nil {
		return err
	}
	demoPasswordHash = hash
	demoUsers.reset()
	return nil
}

// hashPassword 生成 bcrypt 哈希。
//
// 空口令返回空串而不是哈希：空串表示"该账号未设置口令"，登录时直接判定失败。
// 若把空口令也哈希，"" 会成为一个可用的登录口令，那是更糟的结果。
func hashPassword(password string) (string, error) {
	if password == "" {
		return "", nil
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
	if err != nil {
		return "", err
	}
	return string(hash), nil
}

// 合法的角色与密级取值。与链上 AccessControl 合约的 Role / DataLevel 枚举对应：
//
//	Role:      NONE / AUDITOR / OPERATOR / MANAGER / ADMIN
//	DataLevel: PUBLIC / INTERNAL / CONFIDENTIAL / SECRET / TOP_SECRET
//
// 业务侧使用中文角色名与 L1-L4 密级标识（与前端展示、mock 数据一致）。
var demoRoles = []string{"管理员", "风控审核员", "普通柜员", "客服坐席"}

// roleRank 给出各角色可访问的最高密级序号，用于校验「角色-密级」搭配是否合理。
var roleRank = map[string]int{
	"管理员":   4,
	"风控审核员": 3,
	"普通柜员":  2,
	"客服坐席":  2,
}

// dataLevelMeta 描述四级数据密级，字段与前端 mockDataLevels() 一致。
type dataLevelMeta struct {
	Level  string `json:"level"`
	Desc   string `json:"desc"`
	Fields string `json:"fields"`
	Rank   int    `json:"rank"`
}

var demoDataLevels = []dataLevelMeta{
	{Level: "L1", Desc: "公开数据", Fields: "无", Rank: 1},
	{Level: "L2", Desc: "内部数据", Fields: "基础客户信息", Rank: 2},
	{Level: "L3", Desc: "敏感数据", Fields: "账户余额、交易明细", Rank: 3},
	{Level: "L4", Desc: "高度敏感", Fields: "身份证、卡号、征信", Rank: 4},
}

// userStore 是并发安全的内存用户存储（gin 会并发处理请求）。
type userStore struct {
	mu     sync.RWMutex
	users  []*demoUser
	nextID int
}

var demoUsers = &userStore{}

func init() {
	demoUsers.reset()
}

// reset 以固定的演示数据初始化存储（可重复调用，便于测试隔离）。
func (s *userStore) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.users = make([]*demoUser, 0, len(demoSeedUsers))
	for i := range demoSeedUsers {
		u := demoSeedUsers[i] // 值拷贝，避免多个 store 共享同一个指针
		u.passwordHash = demoPasswordHash
		s.users = append(s.users, &u)
	}
	s.nextID = len(s.users) + 1
}

func (s *userStore) list() []*demoUser {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]*demoUser, len(s.users))
	copy(out, s.users)
	return out
}

func (s *userStore) find(id int) (*demoUser, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, u := range s.users {
		if u.ID == id {
			return u, true
		}
	}
	return nil, false
}

func (s *userStore) existsByName(username string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, u := range s.users {
		if u.Username == username {
			return true
		}
	}
	return false
}

func (s *userStore) create(username, role, dataLevel, password string) (*demoUser, error) {
	// 先算哈希再拿锁：bcrypt 约 60ms，持锁计算会阻塞所有其它请求。
	hash, err := hashPassword(password)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	u := &demoUser{
		ID:           s.nextID,
		Username:     username,
		Role:         role,
		DataLevel:    dataLevel,
		passwordHash: hash,
	}
	s.nextID++
	s.users = append(s.users, u)
	return u, nil
}

// verifyPassword 校验用户名与口令。
//
// 账号不存在与口令错误返回同样的结果，调用方对外也只返回统一的 401：
// 区分这两种情况会让攻击者能枚举出哪些账号真实存在。
//
// 未设置口令的账号（passwordHash 为空）一律判定失败，不允许空口令登录。
func (s *userStore) verifyPassword(username, password string) (*demoUser, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, u := range s.users {
		if u.Username != username {
			continue
		}
		if u.passwordHash == "" || password == "" {
			return nil, false
		}
		if err := bcrypt.CompareHashAndPassword(
			[]byte(u.passwordHash), []byte(password),
		); err != nil {
			return nil, false
		}
		return u, true
	}
	return nil, false
}

func (s *userStore) update(id int, role, dataLevel string) (*demoUser, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, u := range s.users {
		if u.ID == id {
			if role != "" {
				u.Role = role
			}
			if dataLevel != "" {
				u.DataLevel = dataLevel
			}
			return u, true
		}
	}
	return nil, false
}

func (s *userStore) delete(id int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i, u := range s.users {
		if u.ID == id {
			s.users = append(s.users[:i], s.users[i+1:]...)
			return true
		}
	}
	return false
}

// ==================== 参数校验 ====================

func isValidRole(role string) bool {
	_, ok := roleRank[role]
	return ok
}

func isValidDataLevel(level string) bool {
	for _, l := range demoDataLevels {
		if l.Level == level {
			return true
		}
	}
	return false
}

// parseUserID 解析路径中的用户 ID，失败时已写入错误响应并返回 false。
func parseUserID(c *gin.Context) (int, bool) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		c.JSON(http.StatusBadRequest, model.Error(400, "invalid user id"))
		return 0, false
	}
	return id, true
}

// ==================== Handler ====================

// DemoListUsers 获取用户列表
// GET /api/users
func (h *Handler) DemoListUsers(c *gin.Context) {
	c.JSON(http.StatusOK, model.Success(demoUsers.list()))
}

// DemoGetUser 获取单个用户
// GET /api/users/:id
func (h *Handler) DemoGetUser(c *gin.Context) {
	id, ok := parseUserID(c)
	if !ok {
		return
	}

	u, found := demoUsers.find(id)
	if !found {
		c.JSON(http.StatusNotFound, model.Error(404, "user not found"))
		return
	}
	c.JSON(http.StatusOK, model.Success(u))
}

// DemoCreateUser 新增用户
// POST /api/users  请求体: { username, role, dataLevel, password? }
func (h *Handler) DemoCreateUser(c *gin.Context) {
	var req struct {
		Username  string `json:"username"`
		Role      string `json:"role"`
		DataLevel string `json:"dataLevel"`
		Password  string `json:"password"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, model.Error(400, "invalid request body"))
		return
	}

	req.Username = strings.TrimSpace(req.Username)
	if req.Username == "" {
		c.JSON(http.StatusBadRequest, model.Error(400, "username is required"))
		return
	}
	if !isValidRole(req.Role) {
		c.JSON(http.StatusBadRequest, model.Error(400, "invalid role: "+req.Role))
		return
	}
	if !isValidDataLevel(req.DataLevel) {
		c.JSON(http.StatusBadRequest, model.Error(400, "invalid dataLevel: "+req.DataLevel))
		return
	}
	// 角色与密级必须匹配：不允许给低权限角色分配超高密级
	if roleRank[req.Role] < levelRank(req.DataLevel) {
		c.JSON(http.StatusBadRequest, model.Error(400,
			"dataLevel exceeds the clearance of role "+req.Role))
		return
	}
	if demoUsers.existsByName(req.Username) {
		c.JSON(http.StatusConflict, model.Error(409, "username already exists"))
		return
	}

	// TODO(contract): 接入 FISCO BCOS Go-SDK 后改为调用 AccessControl.registerUser
	u, err := demoUsers.create(req.Username, req.Role, req.DataLevel, req.Password)
	if err != nil {
		c.JSON(http.StatusInternalServerError, model.Error(500, "failed to store credential"))
		return
	}
	c.JSON(http.StatusCreated, model.Success(u))
}

// DemoUpdateUser 更新用户角色 / 密级
// PUT /api/users/:id  请求体: { role?, dataLevel? }
func (h *Handler) DemoUpdateUser(c *gin.Context) {
	id, ok := parseUserID(c)
	if !ok {
		return
	}

	var req struct {
		Role      string `json:"role"`
		DataLevel string `json:"dataLevel"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, model.Error(400, "invalid request body"))
		return
	}

	if req.Role == "" && req.DataLevel == "" {
		c.JSON(http.StatusBadRequest, model.Error(400, "role or dataLevel is required"))
		return
	}
	if req.Role != "" && !isValidRole(req.Role) {
		c.JSON(http.StatusBadRequest, model.Error(400, "invalid role: "+req.Role))
		return
	}
	if req.DataLevel != "" && !isValidDataLevel(req.DataLevel) {
		c.JSON(http.StatusBadRequest, model.Error(400, "invalid dataLevel: "+req.DataLevel))
		return
	}
	if !demoUsers.existsByID(id) {
		c.JSON(http.StatusNotFound, model.Error(404, "user not found"))
		return
	}

	// 校验更新后的角色-密级组合仍然合法
	current, _ := demoUsers.find(id)
	newRole := req.Role
	if newRole == "" {
		newRole = current.Role
	}
	newLevel := req.DataLevel
	if newLevel == "" {
		newLevel = current.DataLevel
	}
	if roleRank[newRole] < levelRank(newLevel) {
		c.JSON(http.StatusBadRequest, model.Error(400,
			"dataLevel exceeds the clearance of role "+newRole))
		return
	}

	// TODO(contract): 接入后改为调用 updateRole / updateAccessLevel
	u, _ := demoUsers.update(id, req.Role, req.DataLevel)
	c.JSON(http.StatusOK, model.Success(u))
}

// DemoDeleteUser 删除用户
// DELETE /api/users/:id
func (h *Handler) DemoDeleteUser(c *gin.Context) {
	id, ok := parseUserID(c)
	if !ok {
		return
	}

	// 保护内置管理员账号，避免演示过程中把后台锁死
	if u, found := demoUsers.find(id); found && u.Username == "admin" {
		c.JSON(http.StatusForbidden, model.Error(403, "the built-in admin account cannot be deleted"))
		return
	}

	// TODO(contract): 接入后改为调用 AccessControl.deactivateUser（链上仅停用不删除）
	if !demoUsers.delete(id) {
		c.JSON(http.StatusNotFound, model.Error(404, "user not found"))
		return
	}
	c.JSON(http.StatusOK, model.Success(gin.H{"id": id, "deleted": true}))
}

// DemoListRoles 获取角色列表
// GET /api/roles
func (h *Handler) DemoListRoles(c *gin.Context) {
	type roleItem struct {
		Name             string `json:"name"`
		MaxAccessLevel   string `json:"maxAccessLevel"`
		ChainRoleOrdinal int    `json:"chainRoleOrdinal"`
	}

	// 角色名与链上枚举序号的对应关系：
	// NONE=0, AUDITOR=1, OPERATOR=2, MANAGER=3, ADMIN=4
	ordinal := map[string]int{
		"客服坐席":  2, // OPERATOR
		"普通柜员":  2, // OPERATOR
		"风控审核员": 3, // MANAGER
		"管理员":   4, // ADMIN
	}

	items := make([]roleItem, 0, len(demoRoles))
	for _, r := range demoRoles {
		items = append(items, roleItem{
			Name:             r,
			MaxAccessLevel:   "L" + strconv.Itoa(roleRank[r]),
			ChainRoleOrdinal: ordinal[r],
		})
	}
	c.JSON(http.StatusOK, model.Success(items))
}

// DemoListDataLevels 获取数据分级配置
// GET /api/data-levels
func (h *Handler) DemoListDataLevels(c *gin.Context) {
	c.JSON(http.StatusOK, model.Success(demoDataLevels))
}

// ==================== 内部工具 ====================

// levelRank 返回密级标识（L1-L4）对应的序号，未知密级返回 0。
func levelRank(level string) int {
	for _, l := range demoDataLevels {
		if l.Level == level {
			return l.Rank
		}
	}
	return 0
}

// existsByID 判断用户是否存在（供校验阶段使用）。
func (s *userStore) existsByID(id int) bool {
	_, found := s.find(id)
	return found
}
