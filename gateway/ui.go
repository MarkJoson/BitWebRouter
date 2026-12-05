package main

import _ "embed"

//go:embed portal/index.html
var portalPage string

//go:embed portal/ui.css
var portalCSS string

//go:embed portal/ui.js
var portalJS string
