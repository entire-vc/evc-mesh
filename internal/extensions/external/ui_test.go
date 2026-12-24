package external

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/extensions"
)

func helloManifest(domains ...string) extensions.Manifest {
	return extensions.Manifest{
		ID: "hello", Runtime: "external",
		Capabilities: extensions.Capabilities{Network: &extensions.Network{AllowedDomains: domains}},
		External: &extensions.External{
			BaseURLSetting: "hello_url",
			UI: map[string]extensions.ExternalUI{
				SlotSidebarItem: {Path: "/mesh/ui/hello", Title: "Hello"},
				SlotTaskPanel:   {Path: "/mesh/ui/task", Title: "Hello task"},
			},
		},
	}
}

func TestFrameFor(t *testing.T) {
	m := helloManifest("mesh-ext-hello.example.invalid")
	f, err := FrameFor(m, map[string]any{"hello_url": "https://mesh-ext-hello.example.invalid/"}, SlotSidebarItem)
	require.NoError(t, err)
	assert.Equal(t, "https://mesh-ext-hello.example.invalid/mesh/ui/hello", f.URL)
	assert.Equal(t, "https://mesh-ext-hello.example.invalid", f.Origin)

	t.Run("red: host outside allowed_domains", func(t *testing.T) {
		_, err := FrameFor(m, map[string]any{"hello_url": "https://evil.example"}, SlotSidebarItem)
		assert.ErrorIs(t, err, ErrDomainNotAllowed)
	})
	t.Run("red: no allowed_domains declared", func(t *testing.T) {
		_, err := FrameFor(helloManifest(), map[string]any{"hello_url": "https://mesh-ext-hello.example.invalid"}, SlotSidebarItem)
		assert.ErrorIs(t, err, ErrDomainNotAllowed)
	})
	t.Run("red: slot without a screen", func(t *testing.T) {
		_, err := FrameFor(m, map[string]any{"hello_url": "https://mesh-ext-hello.example.invalid"}, "task.badge")
		assert.ErrorIs(t, err, ErrNoScreen)
	})
	t.Run("red: plain http to a public host", func(t *testing.T) {
		_, err := FrameFor(m, map[string]any{"hello_url": "http://mesh-ext-hello.example.invalid"}, SlotSidebarItem)
		assert.Error(t, err)
	})
	t.Run("red: protocol-relative screen path", func(t *testing.T) {
		bad := helloManifest("mesh-ext-hello.example.invalid")
		bad.External.UI[SlotSidebarItem] = extensions.ExternalUI{Path: "//evil.example/x", Title: "x"}
		_, err := FrameFor(bad, map[string]any{"hello_url": "https://mesh-ext-hello.example.invalid"}, SlotSidebarItem)
		assert.ErrorIs(t, err, ErrNoScreen)
	})
}

func TestFrameForSettingsDomain(t *testing.T) {
	keep := helloManifest("{settings.hello_url}")
	f, err := FrameFor(keep, map[string]any{"hello_url": "https://keep.example.invalid"}, SlotSidebarItem)
	require.NoError(t, err)
	assert.Equal(t, "https://keep.example.invalid/mesh/ui/hello", f.URL)
	assert.Equal(t, "https://keep.example.invalid", f.Origin)

	t.Run("red: placeholder names another setting than the service address", func(t *testing.T) {
		m := helloManifest("{settings.keep_url}")
		_, err := FrameFor(m, map[string]any{"hello_url": "https://evil.example", "keep_url": "https://keep.example.invalid"}, SlotSidebarItem)
		assert.ErrorIs(t, err, ErrDomainNotAllowed)
	})
	t.Run("red: placeholder setting missing", func(t *testing.T) {
		m := helloManifest("{settings.keep_url}")
		_, err := FrameFor(m, map[string]any{"hello_url": "https://keep.example.invalid"}, SlotSidebarItem)
		assert.ErrorIs(t, err, ErrDomainNotAllowed)
	})
	t.Run("red: no service address", func(t *testing.T) {
		_, err := FrameFor(keep, map[string]any{}, SlotSidebarItem)
		assert.Error(t, err)
	})
}

func TestExpandAllowedDomains(t *testing.T) {
	settings := map[string]any{"url": "https://keep.example.invalid/", "wild": "*.example.com", "num": 3, "empty": " "}
	assert.Equal(t, []string{"a.example.com", "https://keep.example.invalid/"},
		ExpandAllowedDomains([]string{"a.example.com", "{settings.url}", "{settings.wild}", "{settings.num}", "{settings.empty}", "{settings.none}"}, settings))
	assert.True(t, HostAllowed("keep.example.invalid", ExpandAllowedDomains([]string{"{settings.url}"}, settings)))
	assert.False(t, HostAllowed("x.example.com", ExpandAllowedDomains([]string{"{settings.wild}"}, settings)))
}

func TestHostAllowed(t *testing.T) {
	assert.True(t, HostAllowed("a.example.com", []string{"*.example.com"}))
	assert.False(t, HostAllowed("example.com", []string{"*.example.com"}), "wildcard does not cover the apex")
	assert.False(t, HostAllowed("evilexample.com", []string{"*.example.com"}))
	assert.True(t, HostAllowed("Svc.Example.com", []string{"https://svc.example.com:8443/x"}))
	assert.False(t, HostAllowed("", []string{""}))
}

func TestFrameForWidget(t *testing.T) {
	m := helloManifest("mesh-ext-hello.example.invalid")
	m.Widgets = []extensions.Widget{
		{ID: "status", Title: "Status", Render: extensions.WidgetRender{Frame: &extensions.WidgetFrame{Path: "/mesh/ui/widget"}}},
		{ID: "native", Title: "Native", Render: extensions.WidgetRender{Builtin: "x"}},
	}
	settings := map[string]any{"hello_url": "https://mesh-ext-hello.example.invalid"}
	f, err := FrameForWidget(m, settings, "status")
	require.NoError(t, err)
	assert.Equal(t, "https://mesh-ext-hello.example.invalid/mesh/ui/widget", f.URL)
	assert.Equal(t, "Status", f.Title)

	t.Run("red: unknown widget id", func(t *testing.T) {
		_, err := FrameForWidget(m, settings, "nope")
		assert.ErrorIs(t, err, ErrUnknownWidget)
	})
	t.Run("red: builtin widget has no frame", func(t *testing.T) {
		_, err := FrameForWidget(m, settings, "native")
		assert.ErrorIs(t, err, ErrUnknownWidget)
	})
	t.Run("red: host outside allowed_domains", func(t *testing.T) {
		_, err := FrameForWidget(m, map[string]any{"hello_url": "https://evil.example"}, "status")
		assert.ErrorIs(t, err, ErrDomainNotAllowed)
	})
	t.Run("red: the slot form has no widget screen", func(t *testing.T) {
		_, err := FrameFor(m, settings, SlotDashboardWidget)
		assert.ErrorIs(t, err, ErrNoScreen)
	})
}
