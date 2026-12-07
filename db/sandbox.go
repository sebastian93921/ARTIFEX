package db

import (
	"net"
	"net/url"
	"strconv"
	"strings"
)

// SandboxHostsForTask returns the target hosts a task's agents may reach: scoped
// domains/networks plus every asset attached to the task.
func (d *DB) SandboxHostsForTask(taskID int64) ([]string, error) {
	if d == nil || taskID <= 0 {
		return nil, nil
	}
	var out []string
	rows, err := d.Query(`SELECT COALESCE(domain,''), COALESCE(ip,''), COALESCE(url,'') FROM assets WHERE $1 = ANY(task_ids)`, taskID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var domain, ip, rawURL string
		if err := rows.Scan(&domain, &ip, &rawURL); err != nil {
			rows.Close()
			return nil, err
		}
		out = appendAssetHosts(out, domain, ip, rawURL)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = d.Query(`SELECT kind, COALESCE(domain,''), COALESCE(net::text,''), COALESCE(value,'') FROM task_scope WHERE task_id=$1`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var kind, domain, network, value string
		if err := rows.Scan(&kind, &domain, &network, &value); err != nil {
			return nil, err
		}
		switch kind {
		case "root_domain":
			out = appendHost(out, domain)
			if domain != "" {
				out = appendHost(out, "*."+domain)
			}
		case "subdomain":
			out = appendHost(out, domain)
		case "ip", "cidr":
			out = appendHost(out, network)
		case "keyword", "icp", "company":
			// not a network destination
		default:
			out = appendHost(out, value)
		}
	}
	return out, rows.Err()
}

// SandboxHostsForConversation returns the targets a retest conversation may
// reach: the finding's assets and its task scope.
func (d *DB) SandboxHostsForConversation(convID int64) ([]string, error) {
	if d == nil || convID <= 0 {
		return nil, nil
	}
	var findingID, taskID int64
	err := d.QueryRow(`SELECT fr.finding_id, COALESCE(f.task_id,0) FROM finding_retests fr JOIN findings f ON f.id=fr.finding_id WHERE fr.conversation_id=$1`, convID).Scan(&findingID, &taskID)
	if err != nil {
		return nil, err
	}
	var out []string
	rows, err := d.Query(`SELECT COALESCE(domain,''), COALESCE(ip,''), COALESCE(url,'') FROM assets WHERE id IN (
		SELECT (jsonb_array_elements_text(asset_ids))::bigint FROM findings WHERE id=$1)`, findingID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var domain, ip, rawURL string
		if err := rows.Scan(&domain, &ip, &rawURL); err != nil {
			rows.Close()
			return nil, err
		}
		out = appendAssetHosts(out, domain, ip, rawURL)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if taskID > 0 {
		if taskHosts, err := d.SandboxHostsForTask(taskID); err == nil {
			out = append(out, taskHosts...)
		}
	}
	return out, nil
}

// SandboxAllHosts returns every registered target host. The browser sidecar is
// shared by all agents, so its scope is the union of the estate, not one intent.
func (d *DB) SandboxAllHosts() ([]string, error) {
	if d == nil {
		return nil, nil
	}
	var out []string
	rows, err := d.Query(`SELECT COALESCE(domain,''), COALESCE(ip,''), COALESCE(url,'') FROM assets LIMIT 50000`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var domain, ip, rawURL string
		if err := rows.Scan(&domain, &ip, &rawURL); err != nil {
			rows.Close()
			return nil, err
		}
		out = appendAssetHosts(out, domain, ip, rawURL)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows, err = d.Query(`SELECT kind, COALESCE(domain,''), COALESCE(net::text,'') FROM task_scope`)
	if err != nil {
		return out, nil
	}
	defer rows.Close()
	for rows.Next() {
		var kind, domain, network string
		if err := rows.Scan(&kind, &domain, &network); err != nil {
			return out, nil
		}
		switch kind {
		case "root_domain":
			out = appendHost(out, domain)
			if domain != "" {
				out = appendHost(out, "*."+domain)
			}
		case "subdomain":
			out = appendHost(out, domain)
		case "ip", "cidr":
			out = appendHost(out, network)
		}
	}
	return out, nil
}

// LLMGatewayHosts returns the hosts of every configured LLM endpoint.
func (d *DB) LLMGatewayHosts() []string {
	if d == nil {
		return nil
	}
	rows, err := d.Query(`SELECT base_url FROM llm_profiles WHERE base_url <> ''`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var raw string
		if rows.Scan(&raw) == nil {
			if h := urlHost(raw); h != "" {
				out = append(out, h)
			}
		}
	}
	return out
}

func appendAssetHosts(out []string, domain, ip, rawURL string) []string {
	out = appendHost(out, domain)
	out = appendHost(out, ip)
	out = appendHost(out, urlHost(rawURL))
	return out
}

func urlHost(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

func appendHost(out []string, host string) []string {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return out
	}
	if strings.Contains(host, "/") {
		if _, n, err := net.ParseCIDR(host); err == nil {
			return append(out, n.String())
		}
		return out
	}
	return append(out, host)
}

// ConversationIDFromSession parses the "conv-<id>" transcript session key.
func ConversationIDFromSession(sessionID string) int64 {
	if !strings.HasPrefix(sessionID, "conv-") {
		return 0
	}
	id, _ := strconv.ParseInt(strings.TrimPrefix(sessionID, "conv-"), 10, 64)
	return id
}
