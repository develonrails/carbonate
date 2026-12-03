//go:build gtk

package main

import (
	"github.com/diamondburned/gotk4/pkg/gdk/v4"
	"github.com/diamondburned/gotk4/pkg/gtk/v4"
)

// protonPurple is Proton's brand colour, used as the accent so that the
// buttons a person presses to reach Proton look like they lead there.
const protonPurple = "#6d4aff"

// style is the little CSS the window adds to libadwaita's own. The accent is
// set both ways: the variables are what current libadwaita reads, the named
// colours what older releases did.
const style = `
:root {
	--accent-bg-color: ` + protonPurple + `;
	--accent-fg-color: #ffffff;
}

@define-color accent_bg_color ` + protonPurple + `;
@define-color accent_fg_color #ffffff;

.hero-icon {
	margin-top: 12px;
	margin-bottom: 6px;
}

.hero-tagline {
	margin-top: 6px;
	margin-bottom: 12px;
}

.service-badge {
	background-image: linear-gradient(135deg, #8b6dff, ` + protonPurple + `);
	color: #ffffff;
	border-radius: 10px;
	padding: 9px;
	margin: 9px 0;
}

.footnote {
	margin-top: 12px;
}
`

// loadStyle applies the CSS to every window of the application.
func loadStyle() {
	provider := gtk.NewCSSProvider()
	provider.LoadFromString(style)

	gtk.StyleContextAddProviderForDisplay(gdk.DisplayGetDefault(), provider, gtk.STYLE_PROVIDER_PRIORITY_APPLICATION)
}
