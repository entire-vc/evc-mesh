// Package hostlocalqa implements the contract of the optional host-local QA
// assignment capability (host_local_qa_assignment_v1): policy file loading,
// brief hash validation, and strict parsers for every wire body.
// By default the capability is disabled until MESH_HOSTLOCALQA_POLICY_FILE
// configures a valid external policy file.
package hostlocalqa

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

const (
	// Capability is the only capability this package admits. It is disjoint from
	// the legacy readonly_metadata capability.
	Capability    = "host_local_qa_assignment_v1"
	SchemaVersion = 1

	// PolicyFileEnv configures the optional path to a JSON host-local QA policy.
	PolicyFileEnv = "MESH_HOSTLOCALQA_POLICY_FILE"

	// MaxExpirySeconds bounds both a receiver admission and a delivery.
	MaxExpirySeconds = 8 * 60 * 60

	// Transport is the only producer transport.
	Transport = "iterm"
)

// ErrDisabled is returned when no external host-local QA policy file is configured.
var ErrDisabled = errors.New("hostlocalqa: policy not configured")

// Policy defines an operator-configured host-local QA policy. Unknown fields are a load error.
type Policy struct {
	AgentID              uuid.UUID   `json:"agent_id"`
	AllowedSenderAgents  []uuid.UUID `json:"allowed_sender_agent_ids"`
	ArtifactID           int64       `json:"artifact_id"`
	Candidate            string      `json:"candidate"`
	Capability           string      `json:"capability"`
	DefaultEnabled       bool        `json:"default_enabled"`
	Hostname             string      `json:"hostname"`
	MaxExpirySeconds     int64       `json:"max_expiry_seconds"`
	OperationManifestSHA string      `json:"operation_manifest_sha256"`
	Profile              string      `json:"profile"`
	QAPackageSHA         string      `json:"qa_package_sha256"`
	SchemaVersion        int         `json:"schema_version"`
	SourceTaskID         uuid.UUID   `json:"source_task_id"`
	TextSHA256           string      `json:"text_sha256"`
	Vault                string      `json:"vault"`
	WorkspaceID          uuid.UUID   `json:"workspace_id"`
	Text                 string      `json:"text,omitempty"`
	BriefFile            string      `json:"brief_file,omitempty"`

	// SHA256 is the hash of the exact policy JSON bytes.
	SHA256 string `json:"-"`
}

func sum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// LoadPolicy reads and validates the policy referenced by MESH_HOSTLOCALQA_POLICY_FILE.
// When the env var is unset or empty, it returns (nil, ErrDisabled).
func LoadPolicy() (*Policy, error) {
	path := strings.TrimSpace(os.Getenv(PolicyFileEnv))
	if path == "" {
		return nil, ErrDisabled
	}
	return LoadPolicyFile(path)
}

// LoadPolicyFile reads, parses, and validates a JSON policy file from disk.
func LoadPolicyFile(path string) (*Policy, error) {
	policyBytes, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("hostlocalqa: read policy file: %w", err)
	}
	var p Policy
	dec := json.NewDecoder(bytes.NewReader(policyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("hostlocalqa: parse policy file: %w", err)
	}
	if p.Text == "" && strings.TrimSpace(p.BriefFile) != "" {
		briefPath := p.BriefFile
		if !filepath.IsAbs(briefPath) {
			briefPath = filepath.Join(filepath.Dir(path), briefPath)
		}
		briefBytes, err := os.ReadFile(briefPath)
		if err != nil {
			return nil, fmt.Errorf("hostlocalqa: read brief file: %w", err)
		}
		p.Text = string(briefBytes)
	}
	p.SHA256 = sum(policyBytes)
	if err := p.Validate(); err != nil {
		return nil, err
	}
	return &p, nil
}

// Validate verifies that all required policy invariants and SHA-256 pins hold.
func (p *Policy) Validate() error {
	if p == nil {
		return ErrDisabled
	}
	switch {
	case p.Capability != Capability, p.SchemaVersion != SchemaVersion, p.DefaultEnabled,
		p.MaxExpirySeconds != MaxExpirySeconds, p.WorkspaceID == uuid.Nil, p.AgentID == uuid.Nil,
		p.Hostname == "", len(p.AllowedSenderAgents) == 0,
		p.ArtifactID <= 0, p.Candidate == "", p.SourceTaskID == uuid.Nil,
		!isLowerHex64(p.OperationManifestSHA), !isLowerHex64(p.QAPackageSHA),
		!isLowerHex64(p.TextSHA256), !isLowerHex64(p.SHA256),
		p.Text == "", sum([]byte(p.Text)) != p.TextSHA256:
		return fmt.Errorf("hostlocalqa: policy is inconsistent with the contract")
	}
	return nil
}

func isLowerHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// SenderAllowed reports whether the policy itself lists the sender.
func (p *Policy) SenderAllowed(id uuid.UUID) bool {
	if p == nil {
		return false
	}
	for _, a := range p.AllowedSenderAgents {
		if a == id {
			return true
		}
	}
	return false
}
