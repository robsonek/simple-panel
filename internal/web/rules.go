package web

import (
	"errors"
	"fmt"

	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// What the packages ident and api say about an input is English: root reads it in his terminal, and the agent in its log. The
// pages have a text for each of these rules, which they find by the rule. TestEveryRuleHasAText compares both.

// ruleText is the text for an error next to a field: a rule that the input breaks. Any other error is shown in its own words, so
// only those that are for people may get here.
func ruleText(err error) texts.Text {
	var invalid *ident.Invalid
	var broken *ident.Broken
	switch {
	case errors.As(err, &invalid):
		about, reason := invalidInputs[invalid.What], reasons[invalid.Reason.Rule]
		if about != nil && reason != nil {
			return about(invalid.Input, reason(invalid.Reason.Values))
		}
	case errors.As(err, &broken):
		if text := brokenRules[broken.Rule]; text != nil {
			return text(broken.Values)
		}
	}
	return texts.OnlyEnglish(sentence(err))
}

// number and word are the values of a rule.
func number(values []any, i int) int {
	n, _ := values[i].(int)
	return n
}

func word(values []any, i int) string { return fmt.Sprint(values[i]) }

// invalidInputs has the sentences for inputs, by what they were to be. reason is one of reasons.
var invalidInputs = map[string]func(input string, reason texts.Text) texts.Text{
	"domain": func(input string, reason texts.Text) texts.Text {
		return texts.Of("rules.invalid_domain", "input", input, "reason", reason)
	},
	"schedule": func(input string, reason texts.Text) texts.Text {
		return texts.Of("rules.invalid_schedule", "input", input, "reason", reason)
	},
	"command": func(input string, reason texts.Text) texts.Text {
		return texts.Of("rules.invalid_command", "input", input, "reason", reason)
	},
	"database name": func(input string, reason texts.Text) texts.Text {
		return texts.Of("rules.invalid_database_name", "input", input, "reason", reason)
	},
	"e-mail address": func(input string, reason texts.Text) texts.Text {
		return texts.Of("rules.invalid_email", "input", input, "reason", reason)
	},
	"address": func(input string, reason texts.Text) texts.Text {
		return texts.Of("rules.invalid_address", "input", input, "reason", reason)
	},
	"PHP version": func(input string, reason texts.Text) texts.Text {
		return texts.Of("rules.invalid_php_version", "input", input, "reason", reason)
	},
	"port": func(input string, reason texts.Text) texts.Text {
		return texts.Of("rules.invalid_port", "input", input, "reason", reason)
	},
	"proxy target": func(input string, reason texts.Text) texts.Text {
		return texts.Of("rules.invalid_target", "input", input, "reason", reason)
	},
	"public directory": func(input string, reason texts.Text) texts.Text {
		return texts.Of("rules.invalid_directory", "input", input, "reason", reason)
	},
	"SSH key": func(input string, reason texts.Text) texts.Text {
		return texts.Of("rules.invalid_ssh_key", "input", input, "reason", reason)
	},
	"name": func(input string, reason texts.Text) texts.Text {
		return texts.Of("rules.invalid_name", "input", input, "reason", reason)
	},
	"note": func(input string, reason texts.Text) texts.Text {
		return texts.Of("rules.invalid_note", "input", input, "reason", reason)
	},
}

// reasons has what is wrong with an input, for behind a colon: without a capital letter and a point.
var reasons = map[string]func(v []any) texts.Text{
	`the schedule is too long`:                                 func(_ []any) texts.Text { return texts.Of("rules.schedule_long") },
	`control and non-ASCII characters are not allowed`:         func(_ []any) texts.Text { return texts.Of("rules.only_ascii") },
	`use five fields, or @hourly, @daily, @weekly or @monthly`: func(_ []any) texts.Text { return texts.Of("rules.five_fields") },
	`field %d is not a valid number, range or step`:            func(v []any) texts.Text { return texts.Of("rules.field_of_schedule", "field", number(v, 0)) },
	`it is empty`: func(_ []any) texts.Text { return texts.Of("rules.empty") },
	`it is longer than %d bytes; put longer ones into a script of the site`:                                   func(v []any) texts.Text { return texts.Of("rules.many_bytes", "n", number(v, 0)) },
	`use one line without tabs or other control characters`:                                                   func(_ []any) texts.Text { return texts.Of("rules.one_line") },
	`use up to %d lower-case letters from a to z, digits or _, starting with a letter`:                        func(v []any) texts.Text { return texts.Of("rules.database_letters", "n", number(v, 0)) },
	`it has too many _ for its length, leave some of them out`:                                                func(_ []any) texts.Text { return texts.Of("rules.underscores") },
	`this name is reserved by the database server`:                                                            func(_ []any) texts.Text { return texts.Of("rules.reserved") },
	`a domain name is required`:                                                                               func(_ []any) texts.Text { return texts.Of("rules.domain_required") },
	`enter the name only, without http:// or https://`:                                                        func(_ []any) texts.Text { return texts.Of("rules.name_only") },
	`spaces and control characters are not allowed`:                                                           func(_ []any) texts.Text { return texts.Of("rules.no_spaces") },
	`it contains characters that are not allowed in a domain name`:                                            func(_ []any) texts.Text { return texts.Of("rules.domain_characters") },
	`the name is too long`:                                                                                    func(_ []any) texts.Text { return texts.Of("rules.domain_long") },
	`a full name such as example.com is required`:                                                             func(_ []any) texts.Text { return texts.Of("rules.full_name") },
	`each part must be 1-63 letters, digits or inner hyphens`:                                                 func(_ []any) texts.Text { return texts.Of("rules.domain_parts") },
	`IP addresses are not domain names`:                                                                       func(_ []any) texts.Text { return texts.Of("rules.no_ip") },
	`surrounding spaces are not allowed`:                                                                      func(_ []any) texts.Text { return texts.Of("rules.no_spaces_around") },
	`it must be like name@example.com`:                                                                        func(_ []any) texts.Text { return texts.Of("rules.like_an_address") },
	`enter an address or network such as 192.0.2.7, 192.0.2.0/24 or 2001:db8::/32`:                            func(_ []any) texts.Text { return texts.Of("rules.like_a_network") },
	`write it as an IPv4 address`:                                                                             func(_ []any) texts.Text { return texts.Of("rules.as_ipv4") },
	`this is not a network`:                                                                                   func(_ []any) texts.Text { return texts.Of("rules.no_network") },
	`supported versions are 7.4 and 8.0 to 8.6`:                                                               func(_ []any) texts.Text { return texts.Of("rules.php_versions") },
	`enter a number from 1 to 65535`:                                                                          func(_ []any) texts.Text { return texts.Of("rules.port_number") },
	`start with http:// or https://`:                                                                          func(_ []any) texts.Text { return texts.Of("rules.begin_with_http") },
	`enter only a host and port, without a path`:                                                              func(_ []any) texts.Text { return texts.Of("rules.host_only") },
	`malformed IPv6 address`:                                                                                  func(_ []any) texts.Text { return texts.Of("rules.malformed_ipv6") },
	`the port must be a number from 1 to 65535; put IPv6 addresses in [brackets]`:                             func(_ []any) texts.Text { return texts.Of("rules.port_or_brackets", "begin", "[", "end", "]") },
	`only an IPv6 address without a zone may be in brackets`:                                                  func(_ []any) texts.Text { return texts.Of("rules.zone") },
	`link-local addresses are not allowed`:                                                                    func(_ []any) texts.Text { return texts.Of("rules.no_link_local") },
	`the address of a metadata service is not allowed`:                                                        func(_ []any) texts.Text { return texts.Of("rules.no_metadata") },
	`the host must be a domain name, localhost or an IP address`:                                              func(_ []any) texts.Text { return texts.Of("rules.host") },
	`the path is too long`:                                                                                    func(_ []any) texts.Text { return texts.Of("rules.path_long") },
	`use a relative path such as public or current/public, with letters from a to z or A to Z, digits, . _ -`: func(_ []any) texts.Text { return texts.Of("rules.relative_path") },
	`.. is not allowed`:                                                                                       func(_ []any) texts.Text { return texts.Of("rules.no_way_up") },
	`%s belongs to the panel`:                                                                                 func(v []any) texts.Text { return texts.Of("rules.of_the_panel", "directory", word(v, 0)) },
	`. is not allowed`:                                                                                        func(_ []any) texts.Text { return texts.Of("rules.no_point") },
	`a name cannot start with -`:                                                                              func(_ []any) texts.Text { return texts.Of("rules.no_hyphen_first") },
	`.git and .ssh cannot be served`:                                                                          func(_ []any) texts.Text { return texts.Of("rules.not_served") },
	`the key is too long`:                                                                                     func(_ []any) texts.Text { return texts.Of("rules.key_long") },
	`paste a single line without control characters`:                                                          func(_ []any) texts.Text { return texts.Of("rules.key_one_line") },
	`not a public key`:                                                                                        func(_ []any) texts.Text { return texts.Of("rules.no_public_key") },
	`options before the key type are not allowed`:                                                             func(_ []any) texts.Text { return texts.Of("rules.no_options") },
	`not a usable RSA key`:                                                                                    func(_ []any) texts.Text { return texts.Of("rules.unusable_rsa") },
	`RSA keys need at least 3072 bits; prefer ssh-ed25519`:                                                    func(_ []any) texts.Text { return texts.Of("rules.short_rsa") },
	`use an ssh-ed25519, ECDSA, security key or RSA public key`:                                               func(_ []any) texts.Text { return texts.Of("rules.kinds_of_keys") },
	`it starts or ends with a space`:                                                                          func(_ []any) texts.Text { return texts.Of("rules.space_around") },
	`it is longer than %d characters`:                                                                         func(v []any) texts.Text { return texts.Of("rules.many_characters", "n", number(v, 0)) },
	`use one line without control or formatting characters`:                                                   func(_ []any) texts.Text { return texts.Of("rules.one_line_of_text") },
}

// brokenRules has whole sentences.
var brokenRules = map[string]func(v []any) texts.Text{
	`invalid proxy target: user names and passwords are not allowed`: func(_ []any) texts.Text { return texts.Of("rules.no_password_in_target") },
	`a site can have at most %d redirects`:                           func(v []any) texts.Text { return texts.Of("rules.many_redirects", "n", number(v, 0)) },
	`%s is redirected twice`:                                         func(v []any) texts.Text { return texts.Of("rules.redirected_twice", "path", word(v, 0)) },
	`it closes a circle: %s`:                                         func(v []any) texts.Text { return texts.Of("rules.circle", "paths", word(v, 0)) },
	`a site can block at most %d addresses and networks`:             func(v []any) texts.Text { return texts.Of("rules.many_blocked", "n", number(v, 0)) },
	`%s is given twice`:                                              func(v []any) texts.Text { return texts.Of("rules.given_twice", "what", word(v, 0)) },
	`nobody with an %s address would be asked for the password. Remove the password instead`:            func(v []any) texts.Text { return texts.Of("rules.gate_for_nobody", "kind", word(v, 0)) },
	`%s has addresses of this server itself in it, 127.0.0.1 or ::1. Nobody opens the panel from there`: func(v []any) texts.Text { return texts.Of("rules.gate_for_itself", "network", word(v, 0)) },
	`%s has addresses of Cloudflare in it, so nobody who comes through its proxy would be asked`:        func(v []any) texts.Text { return texts.Of("rules.gate_for_cloudflare", "network", word(v, 0)) },
	`at most %d addresses and networks can do without the password`:                                     func(v []any) texts.Text { return texts.Of("rules.many_left_out", "n", number(v, 0)) },
	`together these cover every %s address, so nobody with one could open the site`:                     func(v []any) texts.Text { return texts.Of("rules.covers_all", "kind", word(v, 0)) },
	`the old path must begin with /`:                                                          func(_ []any) texts.Text { return texts.Of("rules.old_begins") },
	`the old path must not have a ? or #; the query of a request does not matter`:             func(_ []any) texts.Text { return texts.Of("rules.old_query") },
	`the old path can only have the letters a to z, digits and / . _ ~ ! * + , = : @ & ( ) -`: func(_ []any) texts.Text { return texts.Of("rules.old_letters") },
	`the old path is longer than %d characters`:                                               func(v []any) texts.Text { return texts.Of("rules.old_long", "n", number(v, 0)) },
	`the old path must not have //, /./ or /../`:                                              func(_ []any) texts.Text { return texts.Of("rules.old_points") },
	`this path belongs to the certificates of Let's Encrypt`:                                  func(_ []any) texts.Text { return texts.Of("rules.old_challenge") },
	`the code must be 301 or 302`:                                                             func(_ []any) texts.Text { return texts.Of("rules.redirect_code") },
	`the new address must be a path or begin with http:// or https://, without spaces, quotes and $ ; { }. Write other characters encoded, such as %20, and international domains as xn--`: func(_ []any) texts.Text { return texts.Of("rules.new_letters", "signs", "$ ; { }") },
	`the new address is longer than %d characters`:                                                 func(v []any) texts.Text { return texts.Of("rules.new_long", "n", number(v, 0)) },
	`a % in the new address must have two hexadecimal digits after it (0 to 9, A to F), as in %20`: func(_ []any) texts.Text { return texts.Of("rules.new_encoding") },
	`it leads to itself`:           func(_ []any) texts.Text { return texts.Of("rules.to_itself") },
	`the new address is not valid`: func(_ []any) texts.Text { return texts.Of("rules.new_invalid") },
	`the new address must begin with http:// or https:// if it leads to another site`:   func(_ []any) texts.Text { return texts.Of("rules.new_other_site") },
	`the new address must begin with /, http:// or https://`:                            func(_ []any) texts.Text { return texts.Of("rules.new_begins") },
	`the new address must not have a user name or password`:                             func(_ []any) texts.Text { return texts.Of("rules.new_password") },
	`the port in the new address must be a number from 1 to 65535`:                      func(_ []any) texts.Text { return texts.Of("rules.new_port") },
	`the user name must have 1 to 64 letters from a to z or A to Z, digits, . _ @ or -`: func(_ []any) texts.Text { return texts.Of("rules.site_user") },
	`the password must have %d to %d characters`: func(v []any) texts.Text {
		return texts.Of("rules.password_length", "least", number(v, 0), "most", number(v, 1))
	},
	`the password can only have the letters a to z, digits, spaces and the usual symbols`:                                  func(_ []any) texts.Text { return texts.Of("rules.password_letters") },
	`a site whose network is open reaches everything, so it has no exceptions`:                                             func(_ []any) texts.Text { return texts.Of("rules.open_has_no_exceptions") },
	`a site whose network is open reaches everything, so also its application`:                                             func(_ []any) texts.Text { return texts.Of("rules.open_has_application") },
	`the network of a site can have at most %d exceptions`:                                                                 func(v []any) texts.Text { return texts.Of("rules.many_exceptions", "n", number(v, 0)) },
	`port %s of this server is given twice`:                                                                                func(v []any) texts.Text { return texts.Of("rules.port_twice", "port", word(v, 0)) },
	`%s is this server itself: allow a port of this server instead`:                                                        func(v []any) texts.Text { return texts.Of("rules.itself", "network", word(v, 0)) },
	`%s cannot be allowed: at such addresses, clouds hand out the secrets of the server`:                                   func(v []any) texts.Text { return texts.Of("rules.metadata", "network", word(v, 0)) },
	`%s cannot be allowed: there, Azure tells this server what to do. A site only reaches the name server at this address`: func(v []any) texts.Text { return texts.Of("rules.azure", "address", word(v, 0)) },
	`%s is not within a private network, such as 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 100.64.0.0/10 or fc00::/7. What is in the internet, a site reaches without an exception`: func(v []any) texts.Text { return texts.Of("rules.not_private", "network", word(v, 0)) },
}
