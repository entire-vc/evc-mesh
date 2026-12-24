package domain

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type sharedResultFixture struct {
	CanonicalCases []struct {
		Input     string `json:"input"`
		Canonical string `json:"canonical"`
		SHA256    string `json:"sha256"`
	} `json:"canonical_cases"`
	ContentUTF8       string          `json:"content_utf8"`
	Envelope          json.RawMessage `json:"envelope"`
	EnvelopeCanonical string          `json:"envelope_canonical"`
	EnvelopeSHA256    string          `json:"envelope_sha256"`
	ScopeSHA256       string          `json:"scope_sha256"`
	Arm               json.RawMessage `json:"arm"`
	Receipt           json.RawMessage `json:"receipt"`
	Claim             json.RawMessage `json:"claim"`
	Manifest          json.RawMessage `json:"manifest"`
	DeliveryRequest   json.RawMessage `json:"delivery_request"`
	Delivery          json.RawMessage `json:"delivery"`
	Tombstone         json.RawMessage `json:"tombstone"`
	Snapshot          json.RawMessage `json:"snapshot"`
}

func loadSharedResultFixture(t *testing.T) sharedResultFixture {
	t.Helper()
	data, err := os.ReadFile("testdata/shared-result-v1.json")
	require.NoError(t, err)
	var f sharedResultFixture
	require.NoError(t, json.Unmarshal(data, &f))
	return f
}

func TestSharedResultCanonicalPythonGolden(t *testing.T) {
	f := loadSharedResultFixture(t)
	for _, test := range f.CanonicalCases {
		got, err := CanonicalSharedResultJSON([]byte(test.Input))
		require.NoError(t, err)
		require.Equal(t, test.Canonical, string(got))
		require.Equal(t, test.SHA256, SharedResultSHA256(got))
	}
	var envelope SharedResultEnvelope
	require.NoError(t, DecodeSharedResultJSON(f.Envelope, &envelope))
	canonical, digest, scope, err := envelope.Freeze()
	require.NoError(t, err)
	require.Equal(t, f.EnvelopeCanonical, string(canonical))
	require.Equal(t, f.EnvelopeSHA256, digest)
	require.Equal(t, f.ScopeSHA256, scope)
}

func TestSharedResultCanonicalFailClosed(t *testing.T) {
	for _, input := range []string{
		`{"a":1,"a":2}`, `{"a":1,"\u0061":2}`, `{"nested":{"a":1,"a":1}}`,
		`{"ключ":"value"}`, `{"a":1.0}`, `{"a":1e0}`, `{"a":NaN}`, `{"a":Infinity}`,
		`{"a":9223372036854775808}`, `{"a":-9223372036854775809}`,
		`{"a":"\ud800"}`, `{"a":"\udc00"}`, `{"a":"\ud800\u0000"}`,
		`{"a":"\ud800\ud800"}`, `{"a":"\udfff\ud800"}`,
		`{"a":"\ud80x"}`, `{"a":"\ud800`, `{"a":"\x00"}`,
		`{"a":true} {"a":false}`, `{"a":1} garbage`, `{"a":01}`, `{"a":+1}`,
		"\xef\xbb\xbf{}", "{\"a\":\"\xff\"}", "", "[", "}",
		strings.Repeat("[", 66) + "0" + strings.Repeat("]", 66),
		`{"a":"` + strings.Repeat("x", SharedResultMaxJSONBytes) + `"}`,
	} {
		t.Run(input[:min(40, len(input))], func(t *testing.T) {
			data, err := CanonicalSharedResultJSON([]byte(input))
			require.Error(t, err)
			require.Nil(t, data, "invalid JSON must not yield consentable bytes")
		})
	}
}

func sharedResultWireCases(t *testing.T) []struct {
	name string
	raw  json.RawMessage
	new  func() any
} {
	t.Helper()
	f := loadSharedResultFixture(t)
	return []struct {
		name string
		raw  json.RawMessage
		new  func() any
	}{
		{"envelope", f.Envelope, func() any { return &SharedResultEnvelope{} }},
		{"arm", f.Arm, func() any { return &SharedResultArm{} }},
		{"receipt", f.Receipt, func() any { return &SharedResultReceipt{} }},
		{"claim", f.Claim, func() any { return &SharedResultClaim{} }},
		{"manifest", f.Manifest, func() any { return &SharedResultManifest{} }},
		{"delivery_request", f.DeliveryRequest, func() any { return &SharedResultDeliveryRequest{} }},
		{"snapshot", f.Snapshot, func() any { return &SharedResultSnapshot{} }},
		{"delivery", f.Delivery, func() any { return &SharedResultDelivery{} }},
		{"tombstone", f.Tombstone, func() any { return &SharedResultTombstone{} }},
	}
}

func TestSharedResultStrictWireSchemas(t *testing.T) {
	for _, test := range sharedResultWireCases(t) {
		t.Run(test.name, func(t *testing.T) {
			value := test.new()
			require.NoError(t, DecodeSharedResultJSON(test.raw, value)) // positive control
			if validated, ok := value.(interface{ Validate() error }); ok {
				require.NoError(t, validated.Validate())
			}
			encoded, err := json.Marshal(value)
			require.NoError(t, err)
			require.JSONEq(t, string(test.raw), string(encoded))
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(test.raw, &fields))
			for key := range fields {
				original := fields[key]
				delete(fields, key)
				var bad []byte
				bad, err = json.Marshal(fields)
				require.NoError(t, err)
				require.Error(t, DecodeSharedResultJSON(bad, test.new()), "missing %s", key)
				fields[key] = json.RawMessage("null")
				bad, err = json.Marshal(fields)
				require.NoError(t, err)
				require.Error(t, DecodeSharedResultJSON(bad, test.new()), "null %s", key)
				delete(fields, key)
				fields[strings.ToUpper(key)] = original
				bad, err = json.Marshal(fields)
				require.NoError(t, err)
				require.Error(t, DecodeSharedResultJSON(bad, test.new()), "case alias %s", key)
				delete(fields, strings.ToUpper(key))
				fields[key] = original
			}
			fields["unrecognized"] = json.RawMessage("true")
			bad, err := json.Marshal(fields)
			require.NoError(t, err)
			require.Error(t, DecodeSharedResultJSON(bad, test.new()))
			require.Error(t, DecodeSharedResultJSON([]byte("null"), test.new()))
		})
	}
	f := loadSharedResultFixture(t)
	var arm SharedResultArm
	for _, mutation := range []string{
		strings.Replace(string(f.Arm), `"version": 1`, `"version": 1, "extra": true`, 1),
		strings.Replace(string(f.Arm), `"version": 1`, `"version": 1, "version": 1`, 1),
		strings.Replace(string(f.Arm), `"source_task_id":`, `"SOURCE_TASK_ID":`, 1),
		strings.Replace(string(f.Arm), `00000002-0000-4000-8000-000000000001`, `00000002000040008000000000000001`, 1),
	} {
		require.Error(t, DecodeSharedResultJSON([]byte(mutation), &arm))
	}
	require.Error(t, DecodeSharedResultJSON(f.Arm, nil))
	require.Error(t, DecodeSharedResultJSON(f.Arm, (*SharedResultArm)(nil)))
}

func TestSharedResultWireValidationRejectsMissingFields(t *testing.T) {
	for _, test := range sharedResultWireCases(t) {
		t.Run(test.name, func(t *testing.T) {
			value := test.new()
			require.NoError(t, DecodeSharedResultJSON(test.raw, value))
			validated := value.(interface{ Validate() error })
			require.NoError(t, validated.Validate()) // positive control
			fields := reflect.ValueOf(value).Elem()
			for i := 0; i < fields.NumField(); i++ {
				if strings.Contains(fields.Type().Field(i).Tag.Get("json"), "omitempty") {
					continue
				}
				copyValue := test.new()
				require.NoError(t, DecodeSharedResultJSON(test.raw, copyValue))
				reflect.ValueOf(copyValue).Elem().Field(i).SetZero()
				require.Error(t, copyValue.(interface{ Validate() error }).Validate(), "zero %s", fields.Type().Field(i).Name)
			}
		})
	}
}

func TestSharedResultDeliveryRejectsProjectionMutations(t *testing.T) {
	f := loadSharedResultFixture(t)
	for name, mutate := range map[string]func(*SharedResultDelivery){
		"receiver":     func(d *SharedResultDelivery) { d.Manifest.Binding.ReceiverID = uuid.New() },
		"source":       func(d *SharedResultDelivery) { d.Manifest.Binding.SourceTaskID = uuid.New() },
		"export":       func(d *SharedResultDelivery) { d.Envelope.ExportID = uuid.New() },
		"publisher":    func(d *SharedResultDelivery) { d.Manifest.Binding.PublisherID = uuid.New() },
		"name":         func(d *SharedResultDelivery) { d.Manifest.Binding.ResultName += "other" },
		"revision":     func(d *SharedResultDelivery) { d.Manifest.Binding.ResultRevision++ },
		"head":         func(d *SharedResultDelivery) { d.Manifest.Binding.HeadSHA = strings.Repeat("f", 40) },
		"preview":      func(d *SharedResultDelivery) { d.Manifest.Binding.PreviewRef = "https://example.test/other" },
		"scope":        func(d *SharedResultDelivery) { d.Manifest.Binding.ScopeSHA256 = strings.Repeat("f", 64) },
		"envelope":     func(d *SharedResultDelivery) { d.Manifest.Binding.EnvelopeSHA256 = strings.Repeat("f", 64) },
		"outcome":      func(d *SharedResultDelivery) { d.Manifest.Outcome = "rejected" },
		"file-id":      func(d *SharedResultDelivery) { d.Manifest.Artifacts[0].ArtifactID = uuid.New() },
		"file-digest":  func(d *SharedResultDelivery) { d.Manifest.Artifacts[0].SHA256 = strings.Repeat("f", 64) },
		"file-size":    func(d *SharedResultDelivery) { d.Manifest.Artifacts[0].SizeBytes++ },
		"file-byte":    func(d *SharedResultDelivery) { d.Artifacts[0].ContentBase64[0] ^= 1 },
		"extra-file":   func(d *SharedResultDelivery) { d.Artifacts = append(d.Artifacts, d.Artifacts[0]) },
		"missing-file": func(d *SharedResultDelivery) { d.Artifacts = d.Artifacts[:0] },
	} {
		t.Run(name, func(t *testing.T) {
			var d SharedResultDelivery
			require.NoError(t, DecodeSharedResultJSON(f.Delivery, &d))
			require.NoError(t, d.Validate())
			mutate(&d)
			require.Error(t, d.Validate())
		})
	}
}

func TestSharedResultImmutablePreviewAndVerifiedBytes(t *testing.T) {
	f := loadSharedResultFixture(t)
	var envelope SharedResultEnvelope
	require.NoError(t, DecodeSharedResultJSON(f.Envelope, &envelope))
	canonical, digest, scope, err := envelope.Freeze()
	require.NoError(t, err)
	file := SharedResultContent{ExportArtifactID: envelope.Manifest[0].ExportArtifactID, Content: []byte(f.ContentUTF8)}
	verified, err := envelope.VerifyContent([]SharedResultContent{file})
	require.NoError(t, err)
	require.Equal(t, f.ContentUTF8, string(verified[0].Content))
	file.Content[0] = '!'
	require.Equal(t, f.ContentUTF8, string(verified[0].Content), "verified buffers must not alias storage/caller buffers")
	for _, bad := range [][]SharedResultContent{
		nil, {file}, {file, file}, {{ExportArtifactID: uuid.New(), Content: []byte(f.ContentUTF8)}},
		{{ExportArtifactID: file.ExportArtifactID, Content: []byte(f.ContentUTF8 + "extra")}},
	} {
		result, err := envelope.VerifyContent(bad)
		require.Error(t, err)
		require.Nil(t, result, "never return partially verified bytes")
	}
	envelope.Manifest[0].SafeName = "changed.txt"
	envelope.Scope.AllowedFiles[0] = "changed.txt"
	require.Equal(t, f.EnvelopeCanonical, string(canonical))
	require.Equal(t, f.EnvelopeSHA256, digest)
	require.Equal(t, f.ScopeSHA256, scope)
}

func TestSharedResultEnvelopeRejectsUnsafeOrOversizedManifest(t *testing.T) {
	f := loadSharedResultFixture(t)
	for i, mutate := range []func(*SharedResultEnvelope){
		func(e *SharedResultEnvelope) { e.Version = 2 },
		func(e *SharedResultEnvelope) { e.ResultRevision = 0 },
		func(e *SharedResultEnvelope) { e.SourceAssigneeGeneration = 0 },
		func(e *SharedResultEnvelope) { e.Outcome = "unknown" },
		func(e *SharedResultEnvelope) { e.Manifest = nil },
		func(e *SharedResultEnvelope) { e.Manifest = append(e.Manifest, e.Manifest[0]) },
		func(e *SharedResultEnvelope) { e.Manifest[0].SafeName = "../secret" },
		func(e *SharedResultEnvelope) { e.Manifest[0].SafeName = `dir\secret` },
		func(e *SharedResultEnvelope) { e.Manifest[0].SafeName = "bad\nname" },
		func(e *SharedResultEnvelope) { e.Manifest[0].SafeName = ".." },
		func(e *SharedResultEnvelope) { e.Manifest[0].MediaType = "text/plain; charset=utf-8" },
		func(e *SharedResultEnvelope) { e.Manifest[0].MediaType = "garbage" },
		func(e *SharedResultEnvelope) { e.Manifest[0].Size = -1 },
		func(e *SharedResultEnvelope) { e.Manifest[0].Size = SharedResultMaxBytes + 1 },
		func(e *SharedResultEnvelope) { e.Manifest[0].ContentSHA256 = strings.Repeat("A", 64) },
		func(e *SharedResultEnvelope) { e.Scope.AllowedFiles = nil },
		func(e *SharedResultEnvelope) { e.Provenance.Version = 0 },
		func(e *SharedResultEnvelope) { e.Scope.Purpose = "install" },
		func(e *SharedResultEnvelope) { e.ResultName = string([]byte{0xff}) },
	} {
		var envelope SharedResultEnvelope
		require.NoError(t, DecodeSharedResultJSON(f.Envelope, &envelope))
		mutate(&envelope)
		canonical, digest, scope, err := envelope.Freeze()
		require.Error(t, err, "mutation %d", i)
		require.Nil(t, canonical)
		require.Empty(t, digest)
		require.Empty(t, scope)
	}
}

func TestSharedResultLimitsAndManifestOrdering(t *testing.T) {
	f := loadSharedResultFixture(t)
	var envelope SharedResultEnvelope
	require.NoError(t, DecodeSharedResultJSON(f.Envelope, &envelope))
	envelope.Manifest[0].Size = SharedResultMaxBytes
	require.NoError(t, envelope.Validate()) // exact limit is permitted
	other := envelope.Manifest[0]
	other.ExportArtifactID = uuid.MustParse("00000001-0000-4000-8000-000000000002")
	other.SafeName = "other.txt"
	other.Size = 1
	envelope.Manifest = append(envelope.Manifest, other)
	envelope.Scope.AllowedFiles = append(envelope.Scope.AllowedFiles, other.SafeName)
	require.Error(t, envelope.Validate()) // aggregate limit, not just per file
	envelope.Manifest[0].Size = 1
	firstOrder, digest, _, err := envelope.Freeze()
	require.NoError(t, err)
	require.Equal(t, f.EnvelopeSHA256, SharedResultSHA256([]byte(f.EnvelopeCanonical)))
	require.NotEqual(t, envelope.Manifest[0].ExportArtifactID, other.ExportArtifactID, "Freeze must not reorder caller slice")
	envelope.Manifest[0], envelope.Manifest[1] = envelope.Manifest[1], envelope.Manifest[0]
	secondOrder, secondDigest, _, err := envelope.Freeze()
	require.NoError(t, err)
	require.Equal(t, firstOrder, secondOrder)
	require.Equal(t, digest, secondDigest)
	for len(envelope.Manifest) < SharedResultMaxFiles {
		x := other
		x.ExportArtifactID = uuid.New()
		x.SafeName = x.ExportArtifactID.String()
		envelope.Manifest = append(envelope.Manifest, x)
		envelope.Scope.AllowedFiles = append(envelope.Scope.AllowedFiles, x.SafeName)
	}
	require.NoError(t, envelope.Validate())
	x := other
	x.ExportArtifactID, x.SafeName = uuid.New(), "ninth.txt"
	envelope.Manifest = append(envelope.Manifest, x)
	envelope.Scope.AllowedFiles = append(envelope.Scope.AllowedFiles, x.SafeName)
	require.Error(t, envelope.Validate())
}
