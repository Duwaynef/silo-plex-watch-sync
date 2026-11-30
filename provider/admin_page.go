package provider

import (
	_ "embed"
	"encoding/base64"
	"html/template"
	"strings"
)

//go:embed web/admin.js
var adminBrowserScript string

//go:embed web/plex.svg
var adminPlexLogo []byte

//go:embed web/plus-jakarta-sans.woff2
var adminFont []byte

//go:embed web/admin.html
var adminMarkup string

//go:embed web/admin.css
var adminStyles string

var adminSyncPage = template.Must(template.New("admin-sync").Parse(adminMarkup))

func safeAdminTheme(theme string) string {
	theme = strings.ToLower(strings.TrimSpace(theme))
	switch theme {
	case "midnight-cinema", "cinema-light", "cobalt-studio", "oxblood-noir", "evergreen-studio":
		return theme
	default:
		return "midnight-cinema"
	}
}

func adminSyncPageText(csrf, theme string) string {
	var out strings.Builder
	theme = safeAdminTheme(theme)
	if err := adminSyncPage.Execute(&out, map[string]any{
		"CSRF":        csrf,
		"Theme":       theme,
		"AdminScript": template.JS(adminBrowserScript),
		"AdminStyles": template.CSS(adminStyles),
		"PlexLogo":    template.URL("data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString(adminPlexLogo)),
		"AdminFont":   template.CSS(`@font-face{font-family:"Plus Jakarta Sans";font-style:normal;font-weight:200 800;font-display:swap;src:url("data:font/woff2;base64,` + base64.StdEncoding.EncodeToString(adminFont) + `") format("woff2")}`),
	}); err != nil {
		return "<!doctype html><title>Error</title>"
	}
	return out.String()
}
