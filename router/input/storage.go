package input

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

type QueryParam struct {
	Page
	ID       int64  `json:"id"`
	Addr     string `json:"addr"`
	Port     string `json:"port"`
	Root     string `json:"root"`
	Password string `json:"password"`
	Remark   string `json:"remark"`
	Type     string `json:"type"`
	RDB      int    `json:"r_db"`
	Name     string `json:"name"`
}

// UnmarshalJSON keeps compatibility with older frontends that submit the
// Redis logical database number as a quoted string (for example, "0").
// New clients may continue to submit it as a JSON number (for example, 0).
func (p *QueryParam) UnmarshalJSON(data []byte) error {
	var raw struct {
		Page
		ID       int64           `json:"id"`
		Addr     string          `json:"addr"`
		Port     string          `json:"port"`
		Root     string          `json:"root"`
		Password string          `json:"password"`
		Remark   string          `json:"remark"`
		Type     string          `json:"type"`
		RDB      json.RawMessage `json:"r_db"`
		DB       json.RawMessage `json:"db"`
		Name     string          `json:"name"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}

	*p = QueryParam{
		Page:     raw.Page,
		ID:       raw.ID,
		Addr:     raw.Addr,
		Port:     raw.Port,
		Root:     raw.Root,
		Password: raw.Password,
		Remark:   raw.Remark,
		Type:     raw.Type,
		Name:     raw.Name,
	}
	if len(raw.RDB) == 0 || string(raw.RDB) == "null" {
		raw.RDB = raw.DB
	} else if len(raw.DB) != 0 {
		var alternate QueryParam
		if err := json.Unmarshal([]byte(`{"r_db":`+string(raw.DB)+`}`), &alternate); err != nil {
			return err
		}
		var canonical QueryParam
		if err := json.Unmarshal([]byte(`{"r_db":`+string(raw.RDB)+`}`), &canonical); err != nil {
			return err
		}
		if alternate.RDB != canonical.RDB {
			return fmt.Errorf("db 与 r_db 必须一致")
		}
	}
	if len(raw.RDB) == 0 || string(raw.RDB) == "null" {
		return nil
	}
	if err := json.Unmarshal(raw.RDB, &p.RDB); err == nil {
		return nil
	}
	var rdbString string
	if err := json.Unmarshal(raw.RDB, &rdbString); err != nil {
		return fmt.Errorf("r_db must be an integer: %w", err)
	}
	rdb, err := strconv.Atoi(strings.TrimSpace(rdbString))
	if err != nil {
		return fmt.Errorf("r_db must be an integer: %w", err)
	}
	p.RDB = rdb
	return nil
}

type AddParam struct {
	ID       int64  `json:"id"`
	Addr     string `json:"addr"`
	Name     string `json:"name"`
	Port     string `json:"port"`
	Root     string `json:"root"`
	Password string `json:"password"`
	Remark   string `json:"remark"`
	Type     string `json:"type"`
}

type LibParam struct {
	Page
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Root     string `json:"root"`
	Password string `json:"password"`
	Remark   string `json:"remark"`
	Encoding string `json:"encoding"`
}

type LibraryCredentialVerification struct {
	PanelPassword string `json:"panelPassword" binding:"required"`
}

type UpdateLibraryCredentialParam struct {
	PanelPassword string `json:"panelPassword" binding:"required"`
	Password      string `json:"password"`
}

// Validate checks if the fields of AddParam are valid and returns an error if any field is invalid.
func (p *AddParam) Validate() error {
	if err := validateAddr(p.Addr); err != nil {
		return err
	}
	if err := validatePort(p.Port); err != nil {
		return err
	}
	if err := validateRoot(p.Root); err != nil {
		return err
	}
	if err := validateConnectionPassword(p.Password, p.Type, p.ID > 0); err != nil {
		return err
	}
	if err := validateType(p.Type); err != nil {
		return err
	}
	return nil
}

// validateAddr checks if the Addr is a valid IP address or domain name.
func validateAddr(addr string) error {
	addr = strings.TrimSpace(addr)
	if strings.EqualFold(addr, "localhost") {
		return nil
	}
	// Check if it's a valid IP address.
	if net.ParseIP(addr) != nil {
		return nil
	}
	// If not, check if it's a valid domain name.
	if matched, _ := regexp.MatchString(`^([a-zA-Z0-9]([a-zA-Z0-9\-]{0,61}[a-zA-Z0-9])?\.)+[a-zA-Z]{2,}$`, addr); matched {
		return nil
	}
	return fmt.Errorf("invalid Addr: %s. It should be a valid IP address or domain name", addr)
}

// validatePort checks if the Port is within the valid range for ports (1-65535).
func validatePort(port string) error {
	portNum, err := strconv.Atoi(port)
	if err != nil || portNum < 1 || portNum > 65535 {
		return fmt.Errorf("invalid Port: %s. It should be a number between 1 and 65535", port)
	}
	return nil
}

// validateRoot can be customized according to what constitutes a valid Root value in your context.
func validateRoot(root string) error {
	// Placeholder for root validation logic.
	// For example, you might want to check that it's not empty.
	if strings.TrimSpace(root) == "" {
		return fmt.Errorf("Root cannot be empty ")
	}
	return nil
}

// validatePassword can be customized according to your password policy.
func validateConnectionPassword(password, storageType string, update bool) error {
	if strings.ContainsRune(password, 0) || len(password) > 4096 {
		return fmt.Errorf("password contains invalid data")
	}
	if strings.TrimSpace(password) == "" && storageType == "mysql" && !update {
		return fmt.Errorf("MySQL password cannot be empty")
	}
	return nil
}

func validateType(t string) error {
	switch t {
	case "mysql":
		return nil
	case "redis":
		return nil
	}
	return fmt.Errorf("unsupported storage service: %s", t)
}

type IDParam struct {
	ID int64 `json:"id"`
}

type DeleteLibraryParam struct {
	ID          int64  `json:"id" binding:"required"`
	ConfirmName string `json:"confirmName" binding:"required"`
}

type DatabaseBackupParam struct {
	LibraryID int64 `json:"libraryId" binding:"required"`
}

type DatabaseRestoreParam struct {
	CrossDatabase bool   `json:"crossDatabase"`
	LibraryID     int64  `json:"libraryId" binding:"required"`
	BackupID      string `json:"backupId" binding:"required"`
	ConfirmName   string `json:"confirmName" binding:"required"`
}

type DeleteDatabaseBackupParam struct {
	ConfirmName string `json:"confirmName" binding:"required"`
}

var databaseUserPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,31}$`)

func (p *LibParam) Validate() error {
	// A schema name and an account name have different server limits.
	// Keep legacy short ASCII accounts; derive a dedicated safe account otherwise.
	p.Root = ManagedDatabaseUsername(p.Name)
	p.Encoding = strings.ToLower(strings.TrimSpace(p.Encoding))
	if p.ID <= 0 {
		return fmt.Errorf("database connection is required")
	}
	if err := ValidateMySQLDatabaseName(p.Name); err != nil {
		return err
	}
	if strings.TrimSpace(p.Password) != "" {
		if err := validateDatabaseUserPassword(p.Password); err != nil {
			return err
		}
	}
	switch p.Encoding {
	case "", "utf8mb4", "utf8mb3", "utf8", "gbk", "big5":
	default:
		return fmt.Errorf("数据库编码仅支持 utf8mb4、utf8mb3、utf8、gbk 或 big5")
	}
	if p.Encoding == "" || p.Encoding == "utf8" {
		p.Encoding = "utf8mb4"
	}
	return nil
}

// ValidateMySQLDatabaseName is shared by create, delete, backup and restore.
// Quoted schema identifiers allow BMP Unicode; filesystem separators and dots
// are disallowed by MySQL, and supplementary Unicode is not representable.
func ValidateMySQLDatabaseName(name string) error {
	if !utf8.ValidString(name) || utf8.RuneCountInString(name) < 1 || utf8.RuneCountInString(name) > 64 {
		return fmt.Errorf("数据库名称必须包含 1 到 64 个字符")
	}
	if strings.HasSuffix(name, " ") {
		return fmt.Errorf("数据库名称不能以空格结尾")
	}
	for _, ch := range name {
		if ch > 0xffff || unicode.IsControl(ch) || strings.ContainsRune("./\\", ch) {
			return fmt.Errorf("数据库名称不能包含点号、路径分隔符、控制字符或 emoji 等补充 Unicode 字符")
		}
	}
	return nil
}

func ManagedDatabaseUsername(name string) string {
	if databaseUserPattern.MatchString(name) {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	return fmt.Sprintf("db%x", sum[:7])
}

func ValidateDatabaseUserPassword(password string) error {
	return validateDatabaseUserPassword(password)
}

func validateDatabaseUserPassword(password string) error {
	if strings.ContainsRune(password, 0) {
		return fmt.Errorf("database password contains invalid data")
	}
	if length := len(password); length < 12 || length > 128 {
		return fmt.Errorf("database password must contain 12 to 128 characters")
	}
	if strings.TrimSpace(password) != password {
		return fmt.Errorf("database password cannot start or end with whitespace")
	}
	return nil
}
