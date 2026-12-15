package input

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
)

// ContainerEnvironment accepts explicit Docker KEY=VALUE entries as well as
// the Panel's object form. Bare keys must not inherit the Panel's environment.
type ContainerEnvironment map[string]string

type ContainerEnvironmentError struct{}

func (*ContainerEnvironmentError) Error() string {
	return "environment 必须是字符串对象或 KEY=VALUE 字符串数组，键不能重复"
}

func (e *ContainerEnvironment) UnmarshalJSON(data []byte) error {
	data = json.RawMessage(strings.TrimSpace(string(data)))
	if string(data) == "null" {
		*e = nil
		return nil
	}
	if len(data) > 0 && data[0] == '{' {
		decoder := json.NewDecoder(strings.NewReader(string(data)))
		if _, err := decoder.Token(); err != nil {
			return &ContainerEnvironmentError{}
		}
		result := make(ContainerEnvironment)
		for decoder.More() {
			token, err := decoder.Token()
			key, ok := token.(string)
			if err != nil || !ok {
				return &ContainerEnvironmentError{}
			}
			if _, duplicate := result[key]; duplicate {
				return &ContainerEnvironmentError{}
			}
			var raw json.RawMessage
			if decoder.Decode(&raw) != nil {
				return &ContainerEnvironmentError{}
			}
			var value string
			if string(raw) == "null" || json.Unmarshal(raw, &value) != nil {
				return &ContainerEnvironmentError{}
			}
			result[key] = value
		}
		if _, err := decoder.Token(); err != nil {
			return &ContainerEnvironmentError{}
		}
		*e = result
		return nil
	}
	var entries []string
	if json.Unmarshal(data, &entries) != nil {
		return &ContainerEnvironmentError{}
	}
	result := make(ContainerEnvironment, len(entries))
	for _, entry := range entries {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || key == "" {
			return &ContainerEnvironmentError{}
		}
		if _, duplicate := result[key]; duplicate {
			return &ContainerEnvironmentError{}
		}
		result[key] = value
	}
	*e = result
	return nil
}

type ContainerCreateRequest struct {
	Name          string                 `json:"name"`
	Image         string                 `json:"image"`
	Ports         []ContainerPortMapping `json:"ports,omitempty"`
	PortMappings  []ContainerPortMapping `json:"portMappings,omitempty"`
	Network       *string                `json:"network,omitempty"` // Compatibility alias for one network.
	Networks      []string               `json:"networks,omitempty"`
	IPv4          string                 `json:"ipv4,omitempty"`
	IPv6          string                 `json:"ipv6,omitempty"`
	Mounts        []ContainerMount       `json:"mounts,omitempty"`
	Command       []string               `json:"command,omitempty"`
	Entrypoint    []string               `json:"entrypoint,omitempty"`
	AutoRemove    bool                   `json:"autoRemove"`
	Privileged    bool                   `json:"privileged"`
	TTY           bool                   `json:"tty"`
	OpenStdin     bool                   `json:"openStdin"`
	Restart       *string                `json:"restart,omitempty"`
	RestartPolicy *string                `json:"restartPolicy,omitempty"`
	CPUWeight     int                    `json:"cpuWeight,omitempty"`
	CPULimit      float64                `json:"cpuLimit,omitempty"`
	MemoryLimitMB *int64                 `json:"memoryLimitMB,omitempty"`
	MemoryLimit   *int64                 `json:"memoryLimit,omitempty"` // Compatibility alias, in MB.
	Memory        *int64                 `json:"memory,omitempty"`      // Compatibility alias, in MB.
	Labels        map[string]string      `json:"labels,omitempty"`
	Environment   ContainerEnvironment   `json:"environment,omitempty"`
}

// ContainerCPULimitError keeps JSON conversion errors attributable to the
// resource field instead of turning them into a generic request-body error.
type ContainerCPULimitError struct{}

func (*ContainerCPULimitError) Error() string {
	return "cpuLimit 必须为 0 到 256 之间的有限数字或数字字符串，空字符串表示不限制"
}

// Decode form-style numeric CPU values without changing the public float64
// field or the representation consumed by the task engine and Docker adapter.
func (request *ContainerCreateRequest) UnmarshalJSON(data []byte) error {
	type body ContainerCreateRequest
	decoded := body(*request)
	wire := struct {
		*body
		CPULimit json.RawMessage `json:"cpuLimit"`
	}{body: &decoded}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if len(wire.CPULimit) != 0 {
		text := strings.TrimSpace(string(wire.CPULimit))
		if text == "null" {
			text = ""
		} else if strings.HasPrefix(text, `"`) {
			if err := json.Unmarshal(wire.CPULimit, &text); err != nil {
				return &ContainerCPULimitError{}
			}
			text = strings.TrimSpace(text)
		}
		decoded.CPULimit = 0
		if text != "" {
			value, err := strconv.ParseFloat(text, 64)
			if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > 256 {
				return &ContainerCPULimitError{}
			}
			decoded.CPULimit = value
		}
	}
	*request = ContainerCreateRequest(decoded)
	return nil
}

type ContainerPortMapping struct {
	HostIP        string `json:"hostIp,omitempty"`
	HostPort      int    `json:"hostPort"`
	ContainerPort int    `json:"containerPort"`
	Protocol      string `json:"protocol,omitempty"`
}

type ContainerMount struct {
	Type string `json:"type,omitempty"`
	// Mode accepts the UI mount selection when a client includes it. Older
	// clients may omit both type and mode; the service infers that case from
	// whether source is an absolute path or a volume name.
	Mode     string `json:"mode,omitempty"`
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"readOnly"`
}

type ContainerBatchActionRequest struct {
	IDs     []string `json:"ids" binding:"required,min=1"`
	Action  string   `json:"action" binding:"required"`
	Confirm bool     `json:"confirm"`
	Force   bool     `json:"force"`
}

type ContainerActionRequest struct {
	Action  string `json:"action" binding:"required"`
	Confirm bool   `json:"confirm"`
	Force   bool   `json:"force"`
}

type ContainerNetworkActionRequest struct {
	Action  string `json:"action" binding:"required"`
	Network string `json:"network" binding:"required"`
	Confirm bool   `json:"confirm"`
}

type ContainerTerminalTicketRequest struct {
	Password        string `json:"password" binding:"required"`
	ConfirmHighRisk bool   `json:"confirmHighRisk"`
}

type ContainerImagePullRequest struct {
	Reference  string `json:"reference,omitempty"`
	RegistryID uint   `json:"registryId,omitempty"`
	ImageName  string `json:"imageName,omitempty"`
}

type ContainerImageTagRequest struct {
	Reference   string  `json:"reference" binding:"required"`
	Tag         *string `json:"tag,omitempty"`
	RemoveOther bool    `json:"removeOther"`
	Confirm     bool    `json:"confirm"`
}

type ContainerImagePushRequest struct {
	Reference  string `json:"reference,omitempty"`
	RegistryID uint   `json:"registryId,omitempty"`
	ImageName  string `json:"imageName,omitempty"`
}

type ContainerImageBuildRequest struct {
	Name           string            `json:"name" binding:"required"`
	Dockerfile     string            `json:"dockerfile,omitempty"`
	ContextPath    string            `json:"contextPath,omitempty"`
	DockerfilePath string            `json:"dockerfilePath,omitempty"`
	Labels         map[string]string `json:"labels,omitempty"`
	LabelsText     string            `json:"labelsText,omitempty"`
}

type ContainerResourceRequest struct {
	Name        string            `json:"name" binding:"required"`
	Driver      string            `json:"driver,omitempty"`
	Options     map[string]string `json:"options,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
	OptionsText string            `json:"optionsText,omitempty"`
	LabelsText  string            `json:"labelsText,omitempty"`
	NFS         bool              `json:"nfs"`
}

type ContainerBatchDeleteRequest struct {
	IDs     []string `json:"ids" binding:"required,min=1"`
	Confirm bool     `json:"confirm"`
}

type ContainerNetworkRequest struct {
	Name             string            `json:"name" binding:"required"`
	Driver           string            `json:"driver,omitempty"`
	IPv4             bool              `json:"ipv4"`
	IPv4Subnet       string            `json:"ipv4Subnet,omitempty"`
	IPv4Gateway      string            `json:"ipv4Gateway,omitempty"`
	IPv4IPRange      string            `json:"ipv4IpRange,omitempty"`
	IPv4AuxAddresses map[string]string `json:"ipv4AuxAddresses,omitempty"`
	IPv6             bool              `json:"ipv6"`
	IPv6Subnet       string            `json:"ipv6Subnet,omitempty"`
	IPv6Gateway      string            `json:"ipv6Gateway,omitempty"`
	IPv6IPRange      string            `json:"ipv6IpRange,omitempty"`
	IPv6AuxAddresses map[string]string `json:"ipv6AuxAddresses,omitempty"`
	Options          map[string]string `json:"options,omitempty"`
	Labels           map[string]string `json:"labels,omitempty"`
	OptionsText      string            `json:"optionsText,omitempty"`
	LabelsText       string            `json:"labelsText,omitempty"`
}

type ContainerCleanupRequest struct {
	Confirm bool `json:"confirm"`
}

type ContainerRegistryRequest struct {
	Name        string `json:"name"`
	AuthEnabled bool   `json:"authEnabled"`
	Username    string `json:"username,omitempty"`
	Password    string `json:"password,omitempty"`
	Address     string `json:"address"`
	Protocol    string `json:"protocol"`
}

type ContainerConfigRequest struct {
	Raw   *string        `json:"raw"`
	Basic map[string]any `json:"basic,omitempty"`
}

type ContainerRuntimeActionRequest struct {
	Action  string `json:"action" binding:"required"`
	Confirm bool   `json:"confirm"`
}

type ContainerComposeTemplateRequest struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Content     string `json:"content"`
}

type ContainerComposeRequest struct {
	Name               string `json:"name"`
	Content            string `json:"content,omitempty"`
	TemplateID         uint   `json:"templateId,omitempty"`
	PreviewFingerprint string `json:"previewFingerprint,omitempty"`
	Confirm            bool   `json:"confirm"`
}

type ContainerComposeConfigRevealRequest struct {
	PanelPassword string `json:"panelPassword" binding:"required"`
}

type ContainerComposePreviewRequest struct {
	Action        string `json:"action"`
	Name          string `json:"name"`
	Content       string `json:"content,omitempty"`
	TemplateID    uint   `json:"templateId,omitempty"`
	RemoveVolumes bool   `json:"removeVolumes"`
}

type ContainerComposeActionRequest struct {
	Action             string `json:"action"`
	PreviewFingerprint string `json:"previewFingerprint,omitempty"`
	Confirm            bool   `json:"confirm"`
	RemoveVolumes      bool   `json:"removeVolumes"`
}
