// Package docs has the pages of the documentation for users as they are written. Package
// internal/docs makes pages for a browser of them.
package docs

import "embed"

// Files has every page by its name. What is only for developers is not here, so a new page has to
// be added to this list, and to the contents in internal/docs.
//
// The last line has the pages of all other languages.
//
//go:embed README.md installation.md access.md
//go:embed sites.md php.md databases.md redis.md certificates.md ssh.md cron.md programs.md logs.md
//go:embed wordpress.md laravel.md deployment.md
//go:embed backups.md recovery.md
//go:embed server.md notifications.md status.md firewall.md own-settings.md security.md php-without-sury.md
//go:embed */*.md */translated.json
var Files embed.FS
