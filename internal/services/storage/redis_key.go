package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"math"
	"oneinstack/core"
	"oneinstack/internal/models"
	"oneinstack/utils"
	"strings"
	"time"
)

const redisKeyPayloadPurpose = "database.redis-key-task"
const maxRedisKeyBytes = 1 << 20

type RedisKeyRequest struct {
	ConnectionRevision string          `json:"connectionRevision,omitempty"`
	ID                 int64           `json:"id"`
	DB                 int             `json:"db"`
	RDB                *int            `json:"r_db,omitempty"`
	Key                string          `json:"key"`
	Type               string          `json:"type,omitempty"`
	Value              json.RawMessage `json:"value,omitempty"`
	TTL                int64           `json:"ttl"`
	Revision           string          `json:"revision"`
	Delete             bool            `json:"delete,omitempty"`
	Cursor             uint64          `json:"cursor,omitempty"`
	Offset             int64           `json:"offset,omitempty"`
}

type RedisKeyValue struct {
	DB         int    `json:"db"`
	Key        string `json:"key"`
	Type       string `json:"type"`
	Value      any    `json:"value"`
	TTL        int64  `json:"ttl"`
	Revision   string `json:"revision"`
	NextCursor uint64 `json:"nextCursor"`
	NextOffset int64  `json:"nextOffset"`
	Truncated  bool   `json:"truncated"`
}

func (r *RedisKeyRequest) Validate() error {
	if r.RDB != nil {
		if r.DB != 0 && r.DB != *r.RDB {
			return core.NewFieldError(core.ErrBadRequest, "db 与 r_db 必须一致", "db")
		}
		r.DB = *r.RDB
	}
	if r.ID <= 0 {
		return core.NewFieldError(core.ErrBadRequest, "请选择 Redis 连接", "id")
	}
	if r.DB < 0 || r.DB > 65535 {
		return core.NewFieldError(core.ErrBadRequest, "db 逻辑库编号无效", "db")
	}
	if r.Key == "" || len(r.Key) > 1024 {
		return core.NewFieldError(core.ErrBadRequest, "key 必须为 1 到 1024 字节", "key")
	}
	if r.Offset < 0 {
		return core.NewFieldError(core.ErrBadRequest, "offset 不能小于 0", "offset")
	}
	return nil
}

func redisKeyClient(ctx context.Context, r *RedisKeyRequest) (*redis.Client, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	connection, err := loadStorage(r.ID)
	if err != nil {
		return nil, err
	}
	if connection.Type != "redis" {
		return nil, core.NewFieldError(core.ErrBadRequest, "请选择 Redis 类型连接", "id")
	}
	if r.ConnectionRevision != "" && r.ConnectionRevision != redisConnectionRevision(connection) {
		return nil, core.NewFieldError(core.ErrConflict, "Redis 连接目标已变化，请重新读取后操作", "id")
	}
	r.ConnectionRevision = redisConnectionRevision(connection)
	op := NewRedisOP(connection)
	if err := op.ConnectContext(ctx); err != nil {
		return nil, err
	}
	defer op.Close()
	if values, err := op.DB.ConfigGet(ctx, "databases").Result(); err == nil {
		var count int
		_, _ = fmt.Sscan(values["databases"], &count)
		if count > 0 && r.DB >= count {
			return nil, core.NewFieldError(core.ErrBadRequest, fmt.Sprintf("db 必须在 0 到 %d 之间", count-1), "db")
		}
	}
	client := op.clientForDB(r.DB)
	if err := client.Ping(ctx).Err(); err != nil {
		client.Close()
		return nil, wrapConnectionError(err)
	}
	return client, nil
}

func redisKeyState(ctx context.Context, client *redis.Client, key string) (string, string, error) {
	kind, err := client.Type(ctx, key).Result()
	if err != nil {
		return "", "", err
	}
	if kind == "none" {
		return "", "missing", nil
	}
	size, err := client.MemoryUsage(ctx, key).Result()
	if err != nil {
		return "", "", core.NewFieldError(core.ErrBadRequest, "无法确认键大小；请授予 MEMORY USAGE 与 DUMP 权限后重试", "key")
	}
	if size > 2*maxRedisKeyBytes {
		return "", "", core.NewFieldError(core.ErrBadRequest, "此键过大，面板只查看或编辑不超过 1 MB 的键值", "key")
	}
	dump, err := client.Dump(ctx, key).Result()
	if errors.Is(err, redis.Nil) {
		return "", "missing", nil
	}
	if err != nil {
		return "", "", err
	}
	if len(dump) > maxRedisKeyBytes {
		return "", "", core.NewFieldError(core.ErrBadRequest, "键值超过 1 MB，请使用 Redis 客户端处理", "value")
	}
	sum := sha256.Sum256([]byte(dump))
	return dump, hex.EncodeToString(sum[:]), nil
}

func ReadRedisKey(ctx context.Context, r RedisKeyRequest) (*RedisKeyValue, error) {
	client, err := redisKeyClient(ctx, &r)
	if err != nil {
		return nil, err
	}
	defer client.Close()
	_, revision, err := redisKeyState(ctx, client, r.Key)
	if err != nil {
		return nil, err
	}
	result := &RedisKeyValue{DB: r.DB, Key: r.Key, Revision: revision, Type: "none", TTL: -2}
	if revision == "missing" {
		return result, nil
	}
	result.Type, err = client.Type(ctx, r.Key).Result()
	if err != nil {
		return nil, err
	}
	ttl, err := client.TTL(ctx, r.Key).Result()
	if err != nil {
		return nil, err
	}
	result.TTL = int64(ttl / time.Second)
	if ttl < 0 {
		result.TTL = int64(ttl)
	}
	switch result.Type {
	case "string":
		result.Value, err = client.Get(ctx, r.Key).Result()
	case "hash":
		var entries []string
		entries, result.NextCursor, err = client.HScan(ctx, r.Key, r.Cursor, "*", 100).Result()
		value := map[string]string{}
		for i := 0; i+1 < len(entries); i += 2 {
			value[entries[i]] = entries[i+1]
		}
		result.Value = value
		result.Truncated = result.NextCursor != 0
	case "set":
		result.Value, result.NextCursor, err = client.SScan(ctx, r.Key, r.Cursor, "*", 100).Result()
		result.Truncated = result.NextCursor != 0
	case "list":
		var rows []string
		rows, err = client.LRange(ctx, r.Key, r.Offset, r.Offset+99).Result()
		result.Value = rows
		result.NextOffset = r.Offset + int64(len(rows))
		length, e := client.LLen(ctx, r.Key).Result()
		if e != nil {
			return nil, e
		}
		result.Truncated = result.NextOffset < length
	case "zset":
		rows, e := client.ZRangeWithScores(ctx, r.Key, r.Offset, r.Offset+99).Result()
		err = e
		value := map[string]float64{}
		for _, row := range rows {
			value[fmt.Sprint(row.Member)] = row.Score
		}
		result.Value = value
		result.NextOffset = r.Offset + int64(len(rows))
		length, e := client.ZCard(ctx, r.Key).Result()
		if e != nil {
			return nil, e
		}
		result.Truncated = result.NextOffset < length
	default:
		return nil, core.NewFieldError(core.ErrBadRequest, "当前支持 string/hash/list/set/zset 键", "type")
	}
	if err != nil {
		return nil, err
	}
	_, after, err := redisKeyState(ctx, client, r.Key)
	if err != nil {
		return nil, err
	}
	if after != revision {
		return nil, core.NewFieldError(core.ErrConflict, "键值在读取期间变化，请重新读取", "revision")
	}
	return result, nil
}

func validateRedisMutation(r *RedisKeyRequest) error {
	if err := r.Validate(); err != nil {
		return err
	}
	if r.Revision != "missing" {
		if raw, err := hex.DecodeString(r.Revision); err != nil || len(raw) != 32 {
			return core.NewFieldError(core.ErrBadRequest, "请先读取键的 revision 再修改或删除", "revision")
		}
	}
	if r.Delete {
		if r.Revision == "missing" {
			return core.NewFieldError(core.ErrNotFound, "键不存在", "key")
		}
		return nil
	}
	if r.TTL < -1 || r.TTL > 315360000 {
		return core.NewFieldError(core.ErrBadRequest, "ttl 应为秒数，0/-1 表示永久，最多 10 年", "ttl")
	}
	if len(r.Value) > maxRedisKeyBytes {
		return core.NewFieldError(core.ErrBadRequest, "value 不能超过 1 MB", "value")
	}
	invalid := func() error {
		return core.NewFieldError(core.ErrBadRequest, "value 格式无效：string 为 JSON 字符串、hash 为字符串对象、list/set 为字符串数组、zset 为成员到分数的对象；集合必须为 1 到 1000 项", "value")
	}
	switch r.Type {
	case "string":
		var value string
		if len(r.Value) == 0 || r.Value[0] != '"' || json.Unmarshal(r.Value, &value) != nil {
			return invalid()
		}
	case "hash":
		var value map[string]string
		if json.Unmarshal(r.Value, &value) != nil || len(value) == 0 || len(value) > 1000 {
			return invalid()
		}
	case "list", "set":
		var value []string
		if json.Unmarshal(r.Value, &value) != nil || len(value) == 0 || len(value) > 1000 {
			return invalid()
		}
	case "zset":
		var value map[string]float64
		if json.Unmarshal(r.Value, &value) != nil || len(value) == 0 || len(value) > 1000 {
			return invalid()
		}
		for _, score := range value {
			if math.IsNaN(score) || math.IsInf(score, 0) {
				return invalid()
			}
		}
	default:
		return core.NewFieldError(core.ErrBadRequest, "type 仅支持 string/hash/list/set/zset", "type")
	}
	return nil
}

func PreviewRedisMutation(ctx context.Context, r RedisKeyRequest) (string, error) {
	if err := validateRedisMutation(&r); err != nil {
		return "", err
	}
	client, err := redisKeyClient(ctx, &r)
	if err != nil {
		return "", err
	}
	defer client.Close()
	supported, capabilityErr := client.Eval(ctx, `return type(redis.acl_check_cmd)=='function' and 1 or 0`, nil).Int()
	if capabilityErr != nil || supported != 1 {
		return "", core.NewFieldError(core.ErrBadRequest, "键写入需要 Redis 7.0+ 及 EVAL 权限；当前实例未通过能力检查", "id")
	}
	_, revision, err := redisKeyState(ctx, client, r.Key)
	if err != nil {
		return "", err
	}
	if revision != r.Revision {
		return "", core.NewFieldError(core.ErrConflict, "键已变化，请重新读取后确认", "revision")
	}
	return r.ConnectionRevision + "|" + revision, nil
}

func redisConnectionRevision(connection *models.Storage) string {
	data, _ := json.Marshal([]any{connection.ID, connection.Type, connection.Addr, connection.Port, connection.Root})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func QueueRedisMutation(ctx context.Context, r RedisKeyRequest, actor int64) (*models.DatabaseTask, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	connection, err := loadStorage(r.ID)
	if err != nil {
		return nil, err
	}
	if r.ConnectionRevision != "" && r.ConnectionRevision != redisConnectionRevision(connection) {
		return nil, core.NewFieldError(core.ErrConflict, "Redis 连接目标已变化，请重新预览", "id")
	}
	r.ConnectionRevision = redisConnectionRevision(connection)
	if _, err := PreviewRedisMutation(ctx, r); err != nil {
		return nil, err
	}
	data, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	ciphertext, err := utils.EncryptCredential(string(data), redisKeyPayloadPurpose)
	if err != nil {
		return nil, err
	}
	manager, err := DatabaseTaskManager()
	if err != nil {
		return nil, err
	}
	operation := "redis.set"
	if r.Delete {
		operation = "redis.delete"
	}
	return manager.SubmitRedisMutation(r.ID, r.DB, operation, ciphertext, actor)
}

var mutateRedisKeyScript = redis.NewScript(`
local old=redis.call('DUMP',KEYS[1])
if (old or '')~=ARGV[1] then return redis.error_reply('REDIS_KEY_CHANGED') end
if ARGV[2]=='delete' then return redis.call('DEL',KEYS[1]) end
local temporary=KEYS[2]
if redis.call('EXISTS',temporary)~=0 then return redis.error_reply('REDIS_TEMPORARY_CONFLICT') end
local kind=ARGV[2]
local value=cjson.decode(ARGV[3])
if type(redis.acl_check_cmd)~='function' then return redis.error_reply('REDIS_CAPABILITY_UNAVAILABLE') end
local checks={{'DEL',temporary},{'DUMP',temporary},{'PEXPIRE',temporary,60000},{'RESTORE',KEYS[1],ARGV[4],'payload','REPLACE'}}
if kind=='string' then table.insert(checks,{'SET',temporary,'value','PX',60000})
elseif kind=='hash' then table.insert(checks,{'HSET',temporary,'field','value'})
elseif kind=='list' then table.insert(checks,{'RPUSH',temporary,'value'})
elseif kind=='set' then table.insert(checks,{'SADD',temporary,'value'})
elseif kind=='zset' then table.insert(checks,{'ZADD',temporary,1,'member'})
else return redis.error_reply('REDIS_UNSUPPORTED_TYPE') end
for _,command in ipairs(checks) do if not redis.acl_check_cmd(unpack(command)) then return redis.error_reply('REDIS_KEY_PERMISSION_DENIED') end end
if kind=='string' then redis.call('SET',temporary,value,'PX',60000)
elseif kind=='hash' then for key,item in pairs(value) do redis.call('HSET',temporary,key,item) end
elseif kind=='list' then for _,item in ipairs(value) do redis.call('RPUSH',temporary,item) end
elseif kind=='set' then for _,item in ipairs(value) do redis.call('SADD',temporary,item) end
elseif kind=='zset' then for member,score in pairs(value) do redis.call('ZADD',temporary,score,member) end
else return redis.error_reply('REDIS_UNSUPPORTED_TYPE') end
redis.call('PEXPIRE',temporary,60000)
local payload=redis.call('DUMP',temporary)
local result=redis.pcall('RESTORE',KEYS[1],ARGV[4],payload,'REPLACE')
redis.call('DEL',temporary)
if type(result)=='table' and result.err then return redis.error_reply('REDIS_KEY_WRITE_FAILED') end
return 1
`)

func (MySQLDatabaseOperator) MutateRedisKey(ctx context.Context, ciphertext string) error {
	data, err := utils.DecryptCredential(ciphertext, redisKeyPayloadPurpose)
	if err != nil {
		return errors.New("Redis 任务参数无法解密")
	}
	var r RedisKeyRequest
	if json.Unmarshal([]byte(data), &r) != nil {
		return errors.New("Redis 任务参数无效")
	}
	if err := validateRedisMutation(&r); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	client, err := redisKeyClient(ctx, &r)
	if err != nil {
		return err
	}
	defer client.Close()
	dump, revision, err := redisKeyState(ctx, client, r.Key)
	if err != nil {
		return err
	}
	if revision != r.Revision {
		return errors.New("键已变化，未执行修改，请重新读取后预览")
	}
	kind := r.Type
	if r.Delete {
		kind = "delete"
	}
	ttl := r.TTL * 1000
	if ttl < 0 {
		ttl = 0
	}
	_, err = mutateRedisKeyScript.Run(ctx, client, []string{r.Key, r.Key + ":oneinstack:" + uuid.NewString()}, dump, kind, string(r.Value), ttl).Result()
	if err != nil {
		if strings.Contains(err.Error(), "REDIS_KEY_CHANGED") {
			return errors.New("键在执行前变化，未修改，请重新预览")
		}
		return errors.New("Redis 键操作未确认成功，请刷新键值核对结果，并检查 Redis 账号的键及命令权限")
	}
	return nil
}
