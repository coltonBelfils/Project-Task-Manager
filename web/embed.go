package web

import "embed"

// Assets embeds the pure HTML/CSS/JS frontend into the ptm binary.
//
//go:embed index.html css/* js/*
var Assets embed.FS
