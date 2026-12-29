package handlers

import (
	"encoding/json"
	"errors"
	"flatnasgo-backend/config"
	"flatnasgo-backend/models"
	"flatnasgo-backend/utils"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"
)

// usernamePattern 用户名白名单：仅允许字母/数字/下划线/连字符，长度 1~32。
// 用于阻断「用户名路径穿越」（如 ../../public/x 使 filepath.Join(UsersDir, name+".json")
// 逃逸到数据目录之外）以及任何非法文件名字符。
var usernamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)

// validUsername 校验用户名是否合法（详见 usernamePattern 注释）。
func validUsername(name string) bool {
	return usernamePattern.MatchString(name)
}

const minPasswordLength = 8
const maxPasswordBytes = 72 // bcrypt 上限，超出会被静默截断

// validateNewPassword 新设密码的统一校验（注册/管理员建号）。
// 存量账号登录不受影响（不校验旧密码长度，避免锁死已有用户）。
func validateNewPassword(pwd string) string {
	if len(pwd) < minPasswordLength {
		return "Password must be at least 8 characters"
	}
	if len(pwd) > maxPasswordBytes {
		return "Password must be at most 72 bytes"
	}
	return ""
}

var errUserExists = errors.New("user already exists")

// registerMu 串行化「查存在 → 建文件」，消除同名并发注册互相覆盖密码的竞态（H10）。
var registerMu sync.Mutex

// usernameTakenLocked 大小写不敏感地检查用户名是否已被占用
// （Windows 大小写不敏感文件系统下 Admin 与 admin 是同一文件，
// Linux 下也避免两个仅大小写不同的账号造成混淆/夺权观感）。
// 调用方须持有 registerMu。
func usernameTakenLocked(username string) bool {
	if strings.EqualFold(username, "admin") {
		return true
	}
	entries, err := os.ReadDir(config.UsersDir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := strings.TrimSuffix(e.Name(), ".json")
		if strings.EqualFold(name, username) {
			return true
		}
	}
	return false
}

// writeJSONExclusive 以 O_EXCL 独占创建 JSON 文件：文件已存在时返回
// errUserExists 而不是覆盖（注册竞态的最后一道防线）。0600 权限，
// 用户文件含密码哈希。
func writeJSONExclusive(path string, v interface{}) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		if os.IsExist(err) {
			return errUserExists
		}
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	return f.Close()
}

// userFilePath 在用户名合法且拼接结果仍位于 UsersDir 内时，返回该用户的数据文件路径。
// 双重防护：先白名单，再对 Join 结果做前缀兜底，确保路径不逃逸目录。
func userFilePath(username string) (string, bool) {
	if !validUsername(username) {
		return "", false
	}
	p := filepath.Join(config.UsersDir, username+".json")
	root := filepath.Clean(config.UsersDir) + string(os.PathSeparator)
	if !strings.HasPrefix(filepath.Clean(p), root) {
		return "", false
	}
	return p, true
}

func requireAdmin(c *gin.Context) bool {
	if c.GetString("username") == "admin" {
		return true
	}
	c.JSON(http.StatusForbidden, gin.H{"error": "Permission denied"})
	return false
}

func userCount() (int, error) {
	entries, err := os.ReadDir(config.UsersDir)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".json") {
			count++
		}
	}
	return count, nil
}

func persistAuthVersion(userFile string, version int64) error {
	var raw map[string]interface{}
	if err := utils.ReadJSON(userFile, &raw); err != nil {
		return err
	}
	if raw == nil {
		raw = make(map[string]interface{})
	}
	raw["authVersion"] = version
	return utils.WriteJSON(userFile, raw)
}

func Login(c *gin.Context) {
	var req models.LoginRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request"})
		return
	}

	sysConfig := getCachedSystemConfig()

	if sysConfig.AuthMode == "single" && req.Username == "" {
		req.Username = "admin"
	}
	if sysConfig.AuthMode == "multi" && req.Username == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Username is required"})
		return
	}

	if !validUsername(req.Username) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid username"})
		return
	}

	userFile, _ := userFilePath(req.Username)
	if req.Username == "admin" && sysConfig.AuthMode == "single" {
		// Single mode admin data is in data.json
		userFile = filepath.Join(config.DataDir, "data.json")
	}

	var user models.User
	match := false
	usedDefaultPassword := false

	if err := utils.ReadJSON(userFile, &user); err != nil {
		// H2：只有「文件确实不存在」（首次初始化）时才允许为 admin 建默认账号。
		// 文件存在但解析失败（损坏/截断/权限）时绝不覆盖重置——旧逻辑会把
		// data.json 全部配置抹掉并把密码重置为默认 admin，且未授权可触发。
		if req.Username == "admin" && os.IsNotExist(err) {
			hashed, herr := bcrypt.GenerateFromPassword([]byte("admin"), 10)
			if herr != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to hash password"})
				return
			}
			user = models.User{
				Username: "admin",
				Password: string(hashed),
			}
			if werr := utils.WriteJSON(userFile, user); werr != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to create default user"})
				return
			}
			log.Printf("WARNING: created default admin account with default password; change it immediately")
			if bcrypt.CompareHashAndPassword([]byte(user.Password), []byte(req.Password)) == nil {
				match = true
				usedDefaultPassword = true
			}
		} else if os.IsNotExist(err) {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "User not found or password incorrect"})
			return
		} else {
			// 数据文件损坏等异常：报错并保留原文件，等待管理员修复/从备份恢复。
			log.Printf("Login: failed to read user file for %q: %v", req.Username, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "User data is corrupted or unreadable; check server logs and backups"})
			return
		}
	} else {
		storedPwd := user.Password
		if storedPwd == "" {
			// 历史模板无 password 字段时等价于默认口令。存量实例若已改密不会走到这里；
			// 不做强制拒登（避免锁死存量用户），但成功登录时打告警日志督促改密。
			storedPwd = "admin"
			usedDefaultPassword = true
		}

		if len(storedPwd) > 0 && storedPwd[0] == '$' {
			if bcrypt.CompareHashAndPassword([]byte(storedPwd), []byte(req.Password)) == nil {
				match = true
				if req.Password == "admin" {
					usedDefaultPassword = true
				}
			}
		} else if req.Password == storedPwd {
			match = true
			if req.Password == "admin" {
				usedDefaultPassword = true
			}
			// 明文密码迁移为 bcrypt：用 map 回写保留全部顶层字段
			//（旧实现用结构体回写会丢弃 groups/widgets/appConfig 等自定义键）。
			hashed, herr := bcrypt.GenerateFromPassword([]byte(req.Password), 10)
			if herr != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to hash password"})
				return
			}
			var raw map[string]interface{}
			if rerr := utils.ReadJSON(userFile, &raw); rerr != nil {
				log.Printf("Login: plaintext password migration aborted, cannot re-read user file: %v", rerr)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save user"})
				return
			}
			if raw == nil {
				raw = make(map[string]interface{})
			}
			raw["password"] = string(hashed)
			if werr := utils.WriteJSON(userFile, raw); werr != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save user"})
				return
			}
			user.Password = string(hashed)
		}
	}

	if match && usedDefaultPassword {
		log.Printf("WARNING: user %q logged in with the default password; change it immediately", req.Username)
	}

	if match {
		if user.AuthVersion < 1 {
			user.AuthVersion = 1
			if err := persistAuthVersion(userFile, user.AuthVersion); err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save user"})
				return
			}
		}
		token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"username":    req.Username,
			"authVersion": user.AuthVersion,
			"exp":         time.Now().Add(time.Hour * 24 * 30).Unix(),
		})
		tokenString, err := token.SignedString([]byte(config.GetSecretKeyString()))
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to sign token"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"success": true, "token": tokenString, "username": req.Username})
	} else {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Password incorrect"})
	}
}

type AddUserRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type LicenseRequest struct {
	Key string `json:"key"`
}

func initUserFile(username string, hashedPassword string) error {
	userFile, ok := userFilePath(username)
	if !ok {
		return os.ErrInvalid
	}

	userData := map[string]interface{}{
		"username":      username,
		"password":      hashedPassword,
		"groups":        []interface{}{},
		"widgets":       []interface{}{},
		"appConfig":     map[string]interface{}{},
		"rssFeeds":      []interface{}{},
		"rssCategories": []interface{}{},
		"version":       int64(0),
		"authVersion":   int64(1),
	}

	var defaultData map[string]interface{}
	if err := utils.ReadJSON(config.DefaultFile, &defaultData); err == nil {
		// H5：模板复制前强制脱敏。存量 default.json 可能是在修复前保存的，
		// 仍含管理员 amapKey/qweatherPrivateKey 与 protected/shared 分组，
		// 原样复制等于把密钥发给每个新用户。
		template := sanitizeTemplateForNewUser(defaultData)
		for _, key := range []string{"groups", "widgets", "appConfig", "rssFeeds", "rssCategories", "groupOrder"} {
			if v, ok := template[key]; ok {
				userData[key] = v
			}
		}
	}

	// 独占创建：并发同名注册只有一个能成功，其余拿到 errUserExists，
	// 不再出现后写者覆盖先写者密码的竞态。
	return writeJSONExclusive(userFile, userData)
}

func Register(c *gin.Context) {
	sysConfig := getCachedSystemConfig()
	if sysConfig.AuthMode != "multi" {
		c.JSON(http.StatusForbidden, gin.H{"error": "Registration is only available in multi-user mode"})
		return
	}
	if !sysConfig.AllowRegister {
		c.JSON(http.StatusForbidden, gin.H{"error": "Registration is disabled"})
		return
	}

	var req AddUserRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request"})
		return
	}

	if req.Username == "" || req.Password == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Username and password required"})
		return
	}

	if msg := validateNewPassword(req.Password); msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}

	if strings.EqualFold(req.Username, "admin") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Cannot register as admin"})
		return
	}

	if !validUsername(req.Username) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid username (only letters, digits, _ and - are allowed)"})
		return
	}

	hashed, err := bcrypt.GenerateFromPassword([]byte(req.Password), 10)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to hash password"})
		return
	}

	// 串行化查存在+建号，并施加与 AddUser 相同的用户数上限（H10）；
	// initUserFile 内部 O_EXCL 独占创建是竞态的最后一道防线。
	registerMu.Lock()
	defer registerMu.Unlock()
	if count, err := userCount(); err == nil && count >= 1000 {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "User limit reached"})
		return
	}
	if usernameTakenLocked(req.Username) {
		c.JSON(http.StatusConflict, gin.H{"error": "User already exists"})
		return
	}
	if err := initUserFile(req.Username, string(hashed)); err != nil {
		if errors.Is(err, errUserExists) {
			c.JSON(http.StatusConflict, gin.H{"error": "User already exists"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to create user"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"success": true})
}

func GetUsers(c *gin.Context) {
	username := c.GetString("username")
	if username != "admin" {
		c.JSON(http.StatusForbidden, gin.H{"error": "Permission denied"})
		return
	}

	files, err := os.ReadDir(config.UsersDir)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read users directory"})
		return
	}

	var users []string
	for _, file := range files {
		if !file.IsDir() && strings.HasSuffix(file.Name(), ".json") {
			name := strings.TrimSuffix(file.Name(), ".json")
			users = append(users, name)
		}
	}
	c.JSON(http.StatusOK, gin.H{"users": users})
}

func AddUser(c *gin.Context) {
	if !requireAdmin(c) {
		return
	}
	if count, err := userCount(); err == nil && count >= 1000 {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "User limit reached"})
		return
	}
	var req AddUserRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request"})
		return
	}

	if req.Username == "" || req.Password == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Username and password required"})
		return
	}

	if msg := validateNewPassword(req.Password); msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}

	if strings.EqualFold(req.Username, "admin") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Cannot add admin user manually"})
		return
	}

	if !validUsername(req.Username) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid username (only letters, digits, _ and - are allowed)"})
		return
	}

	hashed, err := bcrypt.GenerateFromPassword([]byte(req.Password), 10)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to hash password"})
		return
	}

	registerMu.Lock()
	defer registerMu.Unlock()
	if usernameTakenLocked(req.Username) {
		c.JSON(http.StatusConflict, gin.H{"error": "User already exists"})
		return
	}
	if err := initUserFile(req.Username, string(hashed)); err != nil {
		if errors.Is(err, errUserExists) {
			c.JSON(http.StatusConflict, gin.H{"error": "User already exists"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save user"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"success": true})
}

func DeleteUser(c *gin.Context) {
	currentUsername := c.GetString("username")
	if currentUsername != "admin" {
		c.JSON(http.StatusForbidden, gin.H{"error": "Permission denied"})
		return
	}

	username := c.Param("usr")
	if username == "" || username == "admin" || !validUsername(username) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid username"})
		return
	}

	userFile, _ := userFilePath(username)
	if err := os.Remove(userFile); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to delete user"})
		return
	}

	cleanUserData(username)

	c.JSON(http.StatusOK, gin.H{"success": true})
}

func cleanUserData(username string) {
	memoPattern := filepath.Join(config.DataDir, "memo_"+sanitizeFileName(username)+"_*.json")
	if matches, err := filepath.Glob(memoPattern); err == nil {
		for _, m := range matches {
			_ = os.Remove(m)
		}
	}

	transferUserDir := filepath.Join(config.DocDir, "transfer", "users", username)
	_ = os.RemoveAll(transferUserDir)

	_ = filepath.WalkDir(config.ConfigVersionsDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if strings.HasPrefix(d.Name(), sanitizeFileName(username)+"_") {
			_ = os.Remove(path)
		}
		return nil
	})
}

func sanitizeFileName(name string) string {
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteRune('_')
		}
	}
	s := strings.Trim(b.String(), "_")
	if s == "" {
		return "user"
	}
	return s
}

func UploadLicense(c *gin.Context) {
	if !requireAdmin(c) {
		return
	}
	var req LicenseRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request"})
		return
	}

	licenseFile := filepath.Join(config.DataDir, "license.key")
	if err := os.WriteFile(licenseFile, []byte(req.Key), 0600); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save license"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"success": true})
}
