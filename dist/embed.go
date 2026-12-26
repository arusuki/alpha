// Package web embeds the platform's browser assets.
package web

import "embed"

//go:embed storage-live.js storage-live.css disk-capacity.js disk-capacity.css gpu.js gpu.css member-disk.js clipboard.js status.html status.js status.css index.html usage.js app.js navigation.js platform.js settings.js updates.js mihomo.js dashboard.js process.js containers.js members.js bastion.js interconnect.js interconnect.css cluster.js services.js cluster.css style.css workspace.css motion.css motion.js auth.css auth.js
var Assets embed.FS
