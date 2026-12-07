package storage

import (
	"bufio"
	"context"
	"errors"
	"io"
	"strings"

	"oneinstack/router/input"
)

// rewriteDatabaseDump preserves string/hex payloads and ordinary comments.
// Only schema identifiers in DDL/USE/qualifiers and SQL DEFINER accounts change.
// The import additionally runs as a verified target-only account.
func rewriteDatabaseDump(ctx context.Context, source io.Reader, destination io.Writer, from, to string, rejectPrograms ...bool) error {
	if err := input.ValidateMySQLDatabaseName(from); err != nil {
		return err
	}
	if err := input.ValidateMySQLDatabaseName(to); err != nil {
		return err
	}
	reader := bufio.NewReaderSize(source, 64<<10)
	writer := bufio.NewWriterSize(destination, 64<<10)
	expectSchema := false
	creating := false
	lastWord := ""
	executableComment := false
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		ch, err := reader.ReadByte()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if executableComment && ch == '*' {
			if next, _ := reader.Peek(1); len(next) == 1 && next[0] == '/' {
				reader.ReadByte()
				writer.WriteString("*/")
				executableComment = false
				continue
			}
		}
		if ch == '/' {
			next, _ := reader.Peek(1)
			if len(next) == 1 && next[0] == '*' {
				reader.ReadByte()
				writer.WriteString("/*")
				prefix, _ := reader.Peek(2)
				if len(prefix) > 0 && prefix[0] == '!' {
					reader.ReadByte()
					writer.WriteByte('!')
					executableComment = true
					continue
				}
				if len(prefix) == 2 && prefix[0] == 'M' && prefix[1] == '!' {
					reader.ReadByte()
					reader.ReadByte()
					writer.WriteString("M!")
					executableComment = true
					continue
				}
				if err := copySQLComment(ctx, reader, writer); err != nil {
					return err
				}
				continue
			}
		}
		if ch == '#' {
			writer.WriteByte(ch)
			if err := copySQLLine(ctx, reader, writer); err != nil {
				return err
			}
			continue
		}
		if ch == '-' {
			next, _ := reader.Peek(2)
			if len(next) == 2 && next[0] == '-' && sqlSpace(next[1]) {
				writer.WriteByte(ch)
				if err := copySQLLine(ctx, reader, writer); err != nil {
					return err
				}
				continue
			}
		}
		if ch == '\'' || ch == '"' {
			writer.WriteByte(ch)
			if err := copySQLString(ctx, reader, writer, ch); err != nil {
				return err
			}
			lastWord = ""
			continue
		}
		// Large binary values must not be materialized as identifier tokens.
		if ch == '0' {
			next, _ := reader.Peek(1)
			if len(next) == 1 && (next[0] == 'x' || next[0] == 'X' || next[0] == 'b' || next[0] == 'B') {
				writer.WriteByte(ch)
				prefix, _ := reader.ReadByte()
				writer.WriteByte(prefix)
				for count := 0; ; count++ {
					next, _ = reader.Peek(1)
					if len(next) == 0 || !sqlHex(next[0]) {
						break
					}
					value, _ := reader.ReadByte()
					if err := writer.WriteByte(value); err != nil {
						return err
					}
					if count%(64<<10) == 0 {
						if err := ctx.Err(); err != nil {
							return err
						}
					}
				}
				lastWord = ""
				continue
			}
		}
		if ch == '`' || sqlWordStart(ch) {
			raw, value, err := readSQLIdentifier(reader, ch)
			if err != nil {
				return err
			}
			keyword := ""
			if ch != '`' {
				keyword = strings.ToUpper(value)
			}
			if keyword == "CREATE" {
				creating = true
			}
			if creating && (keyword == "FUNCTION" || keyword == "TRIGGER") && len(rejectPrograms) > 0 && rejectPrograms[0] {
				return errors.New("目标 MySQL 开启了二进制日志且 log_bin_trust_function_creators=0；专用账号无法恢复 FUNCTION/TRIGGER。请由数据库管理员评估并配置该策略后重试，目标库未修改")
			}
			if keyword == "DEFINER" {
				spacing, err := readSQLSpacing(reader)
				if err != nil {
					return err
				}
				next, _ := reader.Peek(1)
				if len(next) == 1 && next[0] == '=' {
					reader.ReadByte()
					if err := discardSQLDefiner(reader); err != nil {
						return err
					}
					writer.WriteString("DEFINER=CURRENT_USER ")
					lastWord = "DEFINER"
					continue
				}
				writer.WriteString(raw)
				writer.WriteString(spacing)
				lastWord = keyword
				continue
			}
			if keyword == "USE" {
				expectSchema = true
				writer.WriteString(raw)
				lastWord = keyword
				continue
			}
			if (keyword == "DATABASE" || keyword == "SCHEMA") && (lastWord == "CREATE" || lastWord == "DROP" || lastWord == "ALTER") {
				expectSchema = true
				writer.WriteString(raw)
				lastWord = keyword
				continue
			}
			if expectSchema && (keyword == "IF" || keyword == "NOT" || keyword == "EXISTS") {
				writer.WriteString(raw)
				continue
			}
			if expectSchema {
				if value != from {
					return errors.New("备份包含其他数据库定义，拒绝跨库导入")
				}
				writer.WriteString(quoteMySQLIdentifier(to))
				expectSchema = false
				lastWord = ""
				continue
			}
			spacing, err := readSQLSpacing(reader)
			if err != nil {
				return err
			}
			next, _ := reader.Peek(1)
			if value == from && len(next) == 1 && next[0] == '.' && sourceSchemaQualifier(reader, lastWord) {
				writer.WriteString(quoteMySQLIdentifier(to))
			} else {
				writer.WriteString(raw)
			}
			writer.WriteString(spacing)
			lastWord = keyword
			continue
		}
		writer.WriteByte(ch)
		if ch == ';' {
			creating = false
		}
		if ch == ';' || ch == '(' || ch == ')' || ch == ',' {
			lastWord = ""
		}
	}
	if executableComment || expectSchema {
		return errors.New("备份 SQL 结构不完整")
	}
	return writer.Flush()
}
func sqlSpace(ch byte) bool { return ch == ' ' || ch == '\n' || ch == '\r' || ch == '\t' || ch == '\f' }
func sqlWordStart(ch byte) bool {
	return ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch == '_' || ch == '$' || ch >= 128
}
func sqlWord(ch byte) bool { return sqlWordStart(ch) || ch >= '0' && ch <= '9' }
func sqlHex(ch byte) bool {
	return ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'f' || ch >= 'A' && ch <= 'F'
}
func readSQLSpacing(reader *bufio.Reader) (string, error) {
	var value strings.Builder
	for {
		next, err := reader.Peek(1)
		if err == io.EOF {
			return value.String(), nil
		}
		if err != nil {
			return "", err
		}
		if !sqlSpace(next[0]) {
			return value.String(), nil
		}
		ch, _ := reader.ReadByte()
		value.WriteByte(ch)
		if value.Len() > 64<<10 {
			return "", errors.New("SQL 标识符间空白超出限制")
		}
	}
}
func readSQLIdentifier(reader *bufio.Reader, first byte) (string, string, error) {
	var raw, value strings.Builder
	raw.WriteByte(first)
	if first != '`' {
		value.WriteByte(first)
	}
	if first == '`' {
		for {
			ch, err := reader.ReadByte()
			if err != nil {
				return "", "", errors.New("SQL 标识符引号不完整")
			}
			raw.WriteByte(ch)
			if ch == '`' {
				next, _ := reader.Peek(1)
				if len(next) == 1 && next[0] == '`' {
					reader.ReadByte()
					raw.WriteByte('`')
					value.WriteByte('`')
					continue
				}
				return raw.String(), value.String(), nil
			}
			value.WriteByte(ch)
			if raw.Len() > 4096 {
				return "", "", errors.New("SQL 标识符超出限制")
			}
		}
	}
	for {
		next, err := reader.Peek(1)
		if err == io.EOF {
			return raw.String(), value.String(), nil
		}
		if err != nil {
			return "", "", err
		}
		if !sqlWord(next[0]) {
			return raw.String(), value.String(), nil
		}
		ch, _ := reader.ReadByte()
		raw.WriteByte(ch)
		value.WriteByte(ch)
		if raw.Len() > 4096 {
			return "", "", errors.New("SQL 标识符超出限制")
		}
	}
}
func copySQLString(ctx context.Context, reader *bufio.Reader, writer *bufio.Writer, quote byte) error {
	for count := 0; ; count++ {
		if count%(64<<10) == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		ch, err := reader.ReadByte()
		if err != nil {
			return errors.New("SQL 字符串不完整")
		}
		if err := writer.WriteByte(ch); err != nil {
			return err
		}
		if ch == '\\' {
			next, err := reader.ReadByte()
			if err != nil {
				return errors.New("SQL 转义不完整")
			}
			if err := writer.WriteByte(next); err != nil {
				return err
			}
			continue
		}
		if ch == quote {
			next, _ := reader.Peek(1)
			if len(next) == 1 && next[0] == quote {
				reader.ReadByte()
				writer.WriteByte(quote)
				continue
			}
			return nil
		}
	}
}
func copySQLComment(ctx context.Context, reader *bufio.Reader, writer *bufio.Writer) error {
	var previous byte
	for count := 0; ; count++ {
		if count%(64<<10) == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		ch, err := reader.ReadByte()
		if err != nil {
			return errors.New("SQL 注释不完整")
		}
		if err := writer.WriteByte(ch); err != nil {
			return err
		}
		if previous == '*' && ch == '/' {
			return nil
		}
		previous = ch
	}
}
func copySQLLine(ctx context.Context, reader *bufio.Reader, writer *bufio.Writer) error {
	for count := 0; ; count++ {
		if count%(64<<10) == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		ch, err := reader.ReadByte()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if err := writer.WriteByte(ch); err != nil {
			return err
		}
		if ch == '\n' {
			return nil
		}
	}
}
func discardSQLDefiner(reader *bufio.Reader) error {
	if _, err := readSQLSpacing(reader); err != nil {
		return err
	}
	account, err := readSQLAccountPart(reader)
	if err != nil {
		return err
	}
	if _, err := readSQLSpacing(reader); err != nil {
		return err
	}
	next, _ := reader.Peek(1)
	if len(next) == 1 && next[0] == '@' {
		reader.ReadByte()
		if _, err := readSQLSpacing(reader); err != nil {
			return err
		}
		_, err := readSQLAccountPart(reader)
		return err
	}
	if strings.EqualFold(account, "CURRENT_USER") {
		if next, _ := reader.Peek(2); string(next) == "()" {
			reader.ReadByte()
			reader.ReadByte()
		}
		return nil
	}
	return errors.New("DEFINER 账号格式不受支持")
}
func readSQLAccountPart(reader *bufio.Reader) (string, error) {
	first, err := reader.ReadByte()
	if err != nil {
		return "", errors.New("DEFINER 账号不完整")
	}
	if first == '`' {
		_, value, err := readSQLIdentifier(reader, first)
		return value, err
	}
	if first == '\'' || first == '"' {
		var value strings.Builder
		for value.Len() < 4096 {
			ch, err := reader.ReadByte()
			if err != nil {
				return "", errors.New("DEFINER 账号不完整")
			}
			if ch == first {
				next, _ := reader.Peek(1)
				if len(next) == 1 && next[0] == first {
					reader.ReadByte()
					value.WriteByte(ch)
					continue
				}
				return value.String(), nil
			}
			if ch == '\\' {
				next, err := reader.ReadByte()
				if err != nil {
					return "", err
				}
				value.WriteByte(next)
			} else {
				value.WriteByte(ch)
			}
		}
		return "", errors.New("DEFINER 账号超出限制")
	}
	if !sqlWordStart(first) {
		return "", errors.New("DEFINER 账号格式无效")
	}
	_, value, err := readSQLIdentifier(reader, first)
	return value, err
}

// In expressions a two-part name is normally a table alias and column. Only
// object positions, three-part identifiers and qualified function calls name
// a schema; changing an alias merely because it equals the source DB is wrong.
func sourceSchemaQualifier(reader *bufio.Reader, previous string) bool {
	switch previous {
	case "FROM", "JOIN", "UPDATE", "INTO", "TABLE", "TABLES", "VIEW", "TRIGGER", "PROCEDURE", "FUNCTION", "EVENT", "REFERENCES", "CALL", "EXISTS":
		return true
	}
	data, _ := reader.Peek(4096)
	if len(data) < 2 || data[0] != '.' {
		return false
	}
	index := 1
	for index < len(data) && sqlSpace(data[index]) {
		index++
	}
	if index >= len(data) {
		return false
	}
	if data[index] == '`' {
		index++
		closed := false
		for index < len(data) {
			if data[index] == '`' {
				if index+1 < len(data) && data[index+1] == '`' {
					index += 2
					continue
				}
				index++
				closed = true
				break
			}
			index++
		}
		if !closed {
			return false
		}
	} else {
		start := index
		for index < len(data) && sqlWord(data[index]) {
			index++
		}
		if index == start {
			return false
		}
	}
	for index < len(data) && sqlSpace(data[index]) {
		index++
	}
	return index < len(data) && (data[index] == '.' || data[index] == '(')
}
