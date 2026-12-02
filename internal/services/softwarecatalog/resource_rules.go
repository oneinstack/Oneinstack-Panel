package softwarecatalog

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
)

type ResourceRule struct {
	Targets               []string `json:"targets"`
	Component             string   `json:"component"`
	Versions              []string `json:"versions"`
	PackageVersions       []string `json:"packageVersions"`
	InstallDiskMiB        int64    `json:"installDiskMiB"`
	BuildPeakMiB          int64    `json:"buildPeakMiB,omitempty"`
	PreferredBuildDiskMiB int64    `json:"preferredBuildDiskMiB,omitempty"`
	BuildMemoryMiB        int64    `json:"buildMemoryMiB"`
	PreferredCores        int      `json:"preferredCores,omitempty"`
	PreferredMemoryMiB    int64    `json:"preferredMemoryMiB"`
	BudgetPercent         int64    `json:"budgetPercent"`
	OverheadPercent       int64    `json:"overheadPercent"`
	WorkerMiB             int64    `json:"workerMiB"`
}

type resourceDocument struct {
	Revision string         `json:"catalogRevision"`
	Rules    []ResourceRule `json:"rules"`
}

// ResourceRules is optional. Never mix rules for a newer catalog with the
// candidate versions from an older local snapshot.
func (m *Manager) ResourceRules(ctx context.Context, revision string) (rules []ResourceRule, err error) {
	if !m.config.Enabled || revision == "" {
		return nil, nil
	}
	m.rulesMu.Lock()
	defer m.rulesMu.Unlock()
	if m.rules.Revision == revision && m.now().Before(m.rulesExpires) {
		return m.rules.Rules, nil
	}
	// Recommendations are optional during installation. Briefly remember
	// failures so rapid edits do not queue a separate network timeout each.
	defer func() {
		if err != nil && ctx.Err() == nil {
			m.rules = resourceDocument{Revision: revision}
			m.rulesExpires = m.now().Add(5 * time.Second)
		}
	}()
	requestCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, strings.TrimRight(m.baseURL.String(), "/")+"/v1/software/resource-rules", nil)
	if err != nil {
		return nil, err
	}
	if m.instanceID != "" {
		req.Header.Set(panelInstanceIDHeader, m.instanceID)
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		m.rules = resourceDocument{Revision: revision}
		m.rulesExpires = m.now().Add(time.Minute)
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("resource rules unavailable")
	}
	var envelope struct {
		Payload   []byte `json:"payload"`
		KeyID     string `json:"keyId"`
		Signature string `json:"signature"`
	}
	if err := decodeLimitedJSON(resp.Body, &envelope); err != nil {
		return nil, err
	}
	key, err := base64.StdEncoding.DecodeString(m.config.TrustedKeys[envelope.KeyID])
	if err != nil || len(key) != ed25519.PublicKeySize {
		return nil, errors.New("untrusted resource rules key")
	}
	signature, err := base64.StdEncoding.DecodeString(envelope.Signature)
	if err != nil || !ed25519.Verify(key, append([]byte("oneinstack-resource-rules-v1\n"), envelope.Payload...), signature) {
		return nil, errors.New("invalid resource rules signature")
	}
	var doc resourceDocument
	if err := json.Unmarshal(envelope.Payload, &doc); err != nil {
		return nil, err
	}
	if doc.Revision != revision {
		return nil, errors.New("resource rules catalog revision mismatch")
	}
	for _, rule := range doc.Rules {
		if rule.BudgetPercent < 1 || rule.BudgetPercent > 100 || rule.OverheadPercent < 0 || rule.OverheadPercent > 1000 || rule.InstallDiskMiB < 0 || rule.BuildPeakMiB < 0 || rule.PreferredBuildDiskMiB < rule.BuildPeakMiB || rule.BuildMemoryMiB < 0 || rule.PreferredCores < 0 || rule.PreferredMemoryMiB < 0 || rule.WorkerMiB < 0 {
			return nil, errors.New("invalid resource rules")
		}
	}
	m.rules = doc
	m.rulesExpires = m.now().Add(time.Minute)
	return doc.Rules, nil
}
