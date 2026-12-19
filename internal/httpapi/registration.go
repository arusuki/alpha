package httpapi

import (
	"encoding/json"
	"regexp"
	"strings"
)

var (
	choiceNodeID      = regexp.MustCompile("^[a-f0-9]{32}$")
	choiceContainerID = regexp.MustCompile("^[a-f0-9]{64}$")
)

func ValidateMemberPassword(password string) error {
	if len(password) < 12 || len(password) > 256 || strings.ContainsAny(password, "\x00\r\n:") {
		return NewError(400, "密码需为 12–256 字节，不能含换行、冒号或 NUL")
	}
	return nil
}

type ContainerChoice struct {
	NodeID      string `json:"node_id"`
	Mode        string `json:"mode"`
	ContainerID string `json:"container_id"`
}

func (c ContainerChoice) ValidateRegistration() error {
	if c.Mode == "skip" && choiceNodeID.MatchString(c.NodeID) && c.ContainerID == "" {
		return nil
	}
	return c.Validate()
}

func (c ContainerChoice) Validate() error {
	if !choiceNodeID.MatchString(c.NodeID) || (c.Mode != "create" && c.Mode != "adopt") || (c.Mode == "create" && c.ContainerID != "") || (c.Mode == "adopt" && !choiceContainerID.MatchString(c.ContainerID)) {
		return NewError(400, "每个节点请选择新建或领养；领养须提供完整容器 ID")
	}
	return nil
}

type Registration struct {
	Containers     []ContainerChoice          `json:"containers"`
	Password       string                     `json:"password"`
	SSHKey         string                     `json:"ssh_public_key"`
	Username       string                     `json:"username"`
	InvitationCode string                     `json:"invitation_code"`
	SchemaRevision int                        `json:"schema_revision"`
	Profile        map[string]json.RawMessage `json:"profile"`
}
