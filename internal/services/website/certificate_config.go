package website

import (
	"context"
	"errors"
	"fmt"
	"oneinstack/internal/models"
	"os"
	"slices"
	"sort"
	"strings"
)

type certificateLayoutConflict struct {
	line   int
	unbind bool
}

func (e *certificateLayoutConflict) Error() string { return e.SafeErrorDetail(e) }
func (e *certificateLayoutConflict) Unwrap() error { return ErrWebsiteConflict }
func (e *certificateLayoutConflict) SafeErrorDetail(error) string {
	if e.unbind {
		return fmt.Sprintf("第 %d 行的 HTTPS server 与面板生成的配置不同，请在配置编辑器核对并迁移自定义配置后再解绑", e.line)
	}
	return fmt.Sprintf("第 %d 行存在同域名的多个或混用 HTTPS server 块，请在配置编辑器合并后再绑定；原配置保持不变", e.line)
}

// ValidateBinding checks ambiguous handwritten TLS layouts before queueing a
// certificate deployment. A single same-domain TLS block remains reusable.
func (deployer *CertificateDeployer) ValidateBinding(ctx context.Context, id int64) error {
	site, err := deployer.service.Get(id)
	if err != nil {
		return err
	}
	if !nginxCompatible(deployer.service.Publisher.Engine) {
		return nil
	}
	name, err := deployer.service.ConfigFile(site)
	if err != nil {
		return err
	}
	data, err := readBoundedFile(name, maxWebServerConfigBytes)
	if err != nil {
		return err
	}
	blocks, err := nginxServerBlocks(string(data))
	if err != nil {
		return err
	}
	domains, _, err := normalizeDomains(site.Domain, site.Name)
	if err != nil {
		return err
	}
	names := map[string]bool{}
	for _, domain := range domains {
		names[domain] = true
	}
	count := 0
	for _, block := range blocks {
		if !block.tls {
			continue
		}
		matches := false
		for _, domain := range strings.Fields(block.names) {
			if names[domain] {
				matches = true
			}
		}
		if !matches {
			continue
		}
		count++
		if count > 1 || block.plain {
			return &certificateLayoutConflict{line: 1 + strings.Count(string(data[:block.start]), "\n")}
		}
	}
	return ctx.Err()
}

type nginxConfigToken struct {
	text              string
	start, end, depth int
}
type nginxServerBlock struct {
	start, end, open  int
	names             string
	tls               bool
	sslListener       bool
	plain             bool
	certificates      [][2]int
	hasCertificate    bool
	hasCertificateKey bool
	hsts              [][2]int
}

// Token spans retain custom configuration byte-for-byte. Quotes, escaped
// characters, comments and ${variables} do not participate in brace balancing.
func nginxConfigTokens(content string) ([]nginxConfigToken, error) {
	var tokens []nginxConfigToken
	depth := 0
	for index := 0; index < len(content); {
		if strings.ContainsRune(" \t\r\n", rune(content[index])) {
			index++
			continue
		}
		if content[index] == '#' {
			for index < len(content) && content[index] != '\n' {
				index++
			}
			continue
		}
		start := index
		if strings.ContainsRune("{};", rune(content[index])) {
			text := content[index : index+1]
			if text == "}" {
				depth--
				if depth < 0 {
					return nil, fmt.Errorf("配置大括号不匹配")
				}
			}
			tokens = append(tokens, nginxConfigToken{text: text, start: start, end: index + 1, depth: depth})
			if text == "{" {
				depth++
			}
			index++
			continue
		}
		var quote byte
		for index < len(content) {
			ch := content[index]
			if ch == '\\' {
				index += 2
				if index > len(content) {
					return nil, fmt.Errorf("配置转义字符不完整")
				}
				continue
			}
			if quote != 0 {
				if ch == quote {
					quote = 0
				}
				index++
				continue
			}
			if ch == '"' || ch == '\'' {
				quote = ch
				index++
				continue
			}
			if ch == '$' && index+1 < len(content) && content[index+1] == '{' {
				end := strings.IndexByte(content[index+2:], '}')
				if end < 0 {
					return nil, fmt.Errorf("配置变量不完整")
				}
				index += end + 3
				continue
			}
			if strings.ContainsRune(" \t\r\n{};#", rune(ch)) {
				break
			}
			index++
		}
		if quote != 0 {
			return nil, fmt.Errorf("配置引号不匹配")
		}
		tokens = append(tokens, nginxConfigToken{text: strings.Trim(content[start:index], "\"'"), start: start, end: index, depth: depth})
	}
	if depth != 0 {
		return nil, fmt.Errorf("配置大括号不匹配")
	}
	return tokens, nil
}

func nginxServerBlocks(content string) ([]nginxServerBlock, error) {
	tokens, err := nginxConfigTokens(content)
	if err != nil {
		return nil, err
	}
	var blocks []nginxServerBlock
	for index := 0; index+1 < len(tokens); index++ {
		if tokens[index].text != "server" || tokens[index].depth != 0 || tokens[index+1].text != "{" {
			continue
		}
		block := nginxServerBlock{start: tokens[index].start, open: tokens[index+1].end}
		var names []string
		end := index + 2
		for ; end < len(tokens); end++ {
			if tokens[end].text == "}" && tokens[end].depth == 0 {
				block.end = tokens[end].end
				break
			}
			if tokens[end].depth != 1 || tokens[end].text == ";" || tokens[end].text == "}" {
				continue
			}
			start := end
			for end < len(tokens) && tokens[end].depth == 1 && tokens[end].text != ";" && tokens[end].text != "{" {
				end++
			}
			if end >= len(tokens) {
				return nil, fmt.Errorf("配置指令不完整")
			}
			if tokens[end].text != ";" {
				continue
			}
			switch tokens[start].text {
			case "server_name":
				for i := start + 1; i < end; i++ {
					names = append(names, strings.ToLower(tokens[i].text))
				}
			case "listen":
				if start+1 < end {
					address := tokens[start+1].text
					if address == "443" || strings.HasSuffix(address, ":443") {
						block.tls = true
						for i := start + 2; i < end; i++ {
							if tokens[i].text == "ssl" {
								block.sslListener = true
							}
						}
					} else {
						block.plain = true
					}
				}
			case "add_header":
				if start+1 < end && strings.EqualFold(tokens[start+1].text, "Strict-Transport-Security") {
					block.hsts = append(block.hsts, [2]int{tokens[start].start, tokens[end].end})
				}
			case "ssl":
				if start+1 < end && tokens[start+1].text == "on" {
					block.sslListener = true
				}
			case "ssl_certificate", "ssl_certificate_key":
				block.certificates = append(block.certificates, [2]int{tokens[start].start, tokens[end].end})
				if start+1 < end && strings.TrimSpace(tokens[start+1].text) != "" {
					if tokens[start].text == "ssl_certificate" {
						block.hasCertificate = true
					}
					if tokens[start].text == "ssl_certificate_key" {
						block.hasCertificateKey = true
					}
				}
			}
		}
		if block.end == 0 {
			return nil, fmt.Errorf("配置 server 块不完整")
		}
		sort.Strings(names)
		block.names = strings.Join(names, " ")
		blocks = append(blocks, block)
		index = end
	}
	return blocks, nil
}

// On a Panel certificate binding, reuse an existing same-domain HTTPS
// server instead of appending another one through the general line merge.
// Ambiguous domains/listeners are left untouched for an explicit config review.
func mergeCertificateBindingConfig(previous, rendered, current string) (string, bool, error) {
	if !strings.Contains(rendered, "ssl_certificate ") {
		return "", false, nil
	}
	desired, err := nginxServerBlocks(rendered)
	if err != nil {
		return "", false, err
	}
	var target *nginxServerBlock
	for index := range desired {
		if desired[index].tls {
			if target != nil {
				return "", false, nil
			}
			target = &desired[index]
		}
	}
	if target == nil {
		return "", false, nil
	}
	actual, err := nginxServerBlocks(current)
	if err != nil {
		return "", false, fmt.Errorf("%w: HTTPS 配置无法安全合并，请先在配置编辑器校验：%v", ErrWebsiteConflict, err)
	}
	var existing *nginxServerBlock
	for index := range actual {
		if actual[index].tls && actual[index].names == target.names {
			if existing != nil || actual[index].plain {
				return "", false, &certificateLayoutConflict{line: 1 + strings.Count(current[:actual[index].start], "\n")}
			}
			existing = &actual[index]
		}
	}
	if existing == nil {
		return "", false, nil
	}
	custom := current[existing.start:existing.end]
	if strings.Contains(custom, "return 301 https://$host$request_uri;") || strings.Contains(custom, "return 308 https://$host$request_uri;") {
		return "", false, fmt.Errorf("%w: 现有 HTTPS server 包含跳转到自身的规则，请先在配置编辑器移除循环跳转", ErrWebsiteConflict)
	}
	// Replace only certificate/key directives; retain custom locations, headers,
	// protocol policy and logs in the HTTPS server.
	previousHSTS := map[string]bool{}
	if blocks, err := nginxServerBlocks(previous); err == nil {
		for _, block := range blocks {
			if block.tls && block.names == target.names {
				for _, span := range block.hsts {
					previousHSTS[previous[span[0]:span[1]]] = true
				}
			}
		}
	}
	removals := append([][2]int(nil), existing.certificates...)
	managedHSTS := len(existing.hsts) == 0
	for _, span := range existing.hsts {
		if previousHSTS[current[span[0]:span[1]]] {
			removals = append(removals, span)
			managedHSTS = true
		}
	}
	var certificateDirectives strings.Builder
	for _, span := range target.certificates {
		certificateDirectives.WriteString("\n    " + rendered[span[0]:span[1]])
	}
	if managedHSTS {
		for _, span := range target.hsts {
			certificateDirectives.WriteString("\n    " + rendered[span[0]:span[1]])
		}
	}
	sort.Slice(removals, func(i, j int) bool { return removals[i][0] < removals[j][0] })
	for index := len(removals) - 1; index >= 0; index-- {
		span := removals[index]
		start, end := span[0]-existing.start, span[1]-existing.start
		custom = custom[:start] + custom[end:]
	}
	open := existing.open - existing.start
	custom = custom[:open] + certificateDirectives.String() + custom[open:]
	withoutCustomTLS := current[:existing.start] + current[existing.end:]
	withoutRenderedTLS := rendered[:target.start] + rendered[target.end:]
	previousHTTP := previous
	if strings.Contains(previous, "ssl_certificate ") {
		blocks, err := nginxServerBlocks(previous)
		if err != nil {
			return "", false, err
		}
		for _, block := range blocks {
			if block.tls && block.names == target.names {
				previousHTTP = previous[:block.start] + previous[block.end:]
				break
			}
		}
	}
	merged := mergeWebsiteSettingsConfig(previousHTTP, withoutRenderedTLS, withoutCustomTLS)
	return strings.TrimSpace(merged) + "\n\n" + custom + "\n", true, nil
}

// Unbind whole managed TLS blocks before the line merge can mistake relocated
// certificate directives for manual additions to the HTTP configuration.
func mergeCertificateUnbindConfig(previous, rendered, current string) (string, bool, error) {
	if !strings.Contains(previous, "ssl_certificate ") || strings.Contains(rendered, "ssl_certificate ") {
		return "", false, nil
	}
	base, err := nginxServerBlocks(previous)
	if err != nil {
		return "", true, err
	}
	actual, err := nginxServerBlocks(current)
	if err != nil {
		return "", true, fmt.Errorf("%w: 无法安全解析待解绑的 HTTPS 配置: %v", ErrWebsiteConflict, err)
	}
	for _, managed := range base {
		if !managed.tls {
			continue
		}
		var match *nginxServerBlock
		for i := range actual {
			block := &actual[i]
			if !block.tls || block.names != managed.names {
				continue
			}
			if match != nil || block.plain {
				return "", true, &certificateLayoutConflict{line: 1 + strings.Count(current[:block.start], "\n"), unbind: true}
			}
			match = block
		}
		previousHTTP := previous[:managed.start] + previous[managed.end:]
		currentHTTP := current
		if match != nil {
			baseBody, baseTLS := certificateBlockParts(previous, managed)
			actualBody, actualTLS := certificateBlockParts(current, *match)
			if !slices.Equal(baseBody, actualBody) || !slices.Equal(baseTLS, actualTLS) {
				return "", true, &certificateLayoutConflict{line: 1 + strings.Count(current[:match.start], "\n"), unbind: true}
			}
			currentHTTP = current[:match.start] + current[match.end:]
		}
		if line := retainedCertificateReference(previous, managed, current, match); line != 0 {
			return "", true, &certificateLayoutConflict{line: line, unbind: true}
		}
		return mergeWebsiteSettingsConfig(previousHTTP, rendered, currentHTTP), true, nil
	}
	return "", false, nil
}

// Do not disable the binding while a retained block still uses its files.
func retainedCertificateReference(previous string, managed nginxServerBlock, current string, removed *nginxServerBlock) int {
	paths := make(map[string]bool)
	for _, span := range managed.certificates {
		tokens, _ := nginxConfigTokens(previous[span[0]:span[1]])
		if len(tokens) >= 3 {
			paths[tokens[1].text] = true
		}
	}
	tokens, _ := nginxConfigTokens(current)
	for i := 0; i+1 < len(tokens); i++ {
		if removed != nil && tokens[i].start >= removed.start && tokens[i].start < removed.end {
			continue
		}
		switch tokens[i].text {
		case "ssl_certificate", "ssl_certificate_key":
			if paths[tokens[i+1].text] {
				return 1 + strings.Count(current[:tokens[i].start], "\n")
			}
		}
	}
	return 0
}

// Binding can move certificate and HSTS directives without changing their
// values. Compare their contents independently of their position in the block.
func certificateBlockParts(content string, block nginxServerBlock) ([]string, []string) {
	spans := append(append([][2]int(nil), block.certificates...), block.hsts...)
	sort.Slice(spans, func(i, j int) bool { return spans[i][0] < spans[j][0] })
	var rest strings.Builder
	var directives []string
	offset := block.start
	for _, span := range spans {
		rest.WriteString(content[offset:span[0]])
		rest.WriteByte(' ')
		tokens, _ := nginxConfigTokens(content[span[0]:span[1]])
		values := make([]string, 0, len(tokens))
		for _, token := range tokens {
			values = append(values, token.text)
		}
		directives = append(directives, strings.Join(values, "\x00"))
		offset = span[1]
	}
	rest.WriteString(content[offset:block.end])
	tokens, _ := nginxConfigTokens(rest.String())
	body := make([]string, 0, len(tokens))
	for _, token := range tokens {
		body = append(body, token.text)
	}
	sort.Strings(directives)
	return body, directives
}

func (service *Service) preserveCustomCertificateConfig(site *models.Website, previous, rendered string) (string, error) {
	configPath, err := service.ConfigFile(site)
	if err != nil {
		return "", err
	}
	current, err := readBoundedFile(configPath, maxWebServerConfigBytes)
	if errors.Is(err, os.ErrNotExist) {
		return rendered, nil
	}
	if err != nil {
		return "", err
	}
	if merged, handled, err := mergeCertificateBindingConfig(previous, rendered, string(current)); handled || err != nil {
		return merged, err
	}
	if merged, handled, err := mergeCertificateUnbindConfig(previous, rendered, string(current)); handled || err != nil {
		return merged, err
	}
	return mergeWebsiteSettingsConfig(previous, rendered, string(current)), nil
}
