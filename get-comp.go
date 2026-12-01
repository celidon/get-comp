package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"sync"

	"golang.org/x/net/html"
)

var productURLs = map[string]string{
	"rancher":   "https://www.suse.com/suse-rancher/support-matrix/all-supported-versions",
	"harvester": "https://www.suse.com/suse-harvester/support-matrix/all-supported-versions",
	"rke2":      "https://www.suse.com/suse-rke2/support-matrix/all-supported-versions",
	"k3s":       "https://www.suse.com/suse-k3s/support-matrix/all-supported-versions",
	"longhorn":  "https://www.suse.com/suse-longhorn/support-matrix/all-supported-versions",
}

// ---------------------------------------------------------------------------
// Ordered JSON Output Structs
// ---------------------------------------------------------------------------

type K8sRange struct {
	Lowest  string `json:"lowest,omitempty"`
	Highest string `json:"highest,omitempty"`
}

type IaCEntry struct {
	Provider                string `json:"provider"`
	ProviderVersion         string `json:"provider_version,omitempty"`
	Rancher2ProviderVersion string `json:"rancher2_provider_version,omitempty"`
}

type MatrixOutput struct {
	Product          string `json:"product"`
	Version          string `json:"version,omitempty"`
	RequestedVersion string `json:"requested_version,omitempty"`
	Error            string `json:"error,omitempty"`

	// Rancher fields (in logical display order)
	Kubernetes           *K8sRange           `json:"kubernetes,omitempty"`
	OS                   map[string][]string `json:"os,omitempty"`
	Fleet                any                 `json:"fleet,omitempty"`
	Longhorn             any                 `json:"longhorn,omitempty"`
	InfrastructureAsCode []IaCEntry          `json:"infrastructure_as_code,omitempty"`
	VirtualCluster       any                 `json:"virtual_cluster,omitempty"`
	AI                   any                 `json:"ai,omitempty"`
	Apps                 any                 `json:"apps,omitempty"`

	// Harvester / Longhorn / Distro fields
	Rancher      any                 `json:"rancher,omitempty"`
	HarvesterK8s any                 `json:"node_driver_kubernetes,omitempty"`
	UpgradePaths any                 `json:"upgrade_paths,omitempty"`
	CCMCSI       any                 `json:"ccm_csi,omitempty"`
	UIExtension  any                 `json:"ui_extension,omitempty"`
	GuestOS      map[string][]string `json:"guest_os,omitempty"`
	Components   map[string]any      `json:"components,omitempty"`
	Hardware     any                 `json:"hardware,omitempty"`

	SourceURL string `json:"source_url"`
}

// ---------------------------------------------------------------------------
// Version Discovery & Latest Resolution (bypasses stale Cloudflare redirects)
// ---------------------------------------------------------------------------

type semverInfo struct {
	maj, min, pat int
	raw           string
}

func discoverProductVersions(client *http.Client, product string) (latestOverall string, latestByMinor map[string]string, err error) {
	indexURL := productURLs[product] + "/"
	req, err := http.NewRequest("GET", indexURL, nil)
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")

	resp, err := client.Do(req)
	if err != nil {
		return "", nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return "", nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, resp.Status)
	}

	doc, err := html.Parse(resp.Body)
	if err != nil {
		return "", nil, err
	}

	// Match exact product URL path segments in <a href="..."> links:
	//   rancher:   /rancher-v2-15-4/
	//   harvester: /harvester-v1-7-x/
	//   longhorn:  /longhorn-v1-9-x/
	//   rke2/k3s:  /rke2-v1-36/
	var slugRe *regexp.Regexp
	switch product {
	case "rancher":
		slugRe = regexp.MustCompile(`(?i)/rancher-v(\d+)-(\d+)-(\d+)/?(?:["?#]|$)`)
	case "harvester", "longhorn":
		slugRe = regexp.MustCompile(fmt.Sprintf(`(?i)/%s-v(\d+)-(\d+)-(?:(\d+)|x)/?(?:["?#]|$)`, regexp.QuoteMeta(product)))
	default: // rke2, k3s
		slugRe = regexp.MustCompile(fmt.Sprintf(`(?i)/%s-v(\d+)-(\d+)(?:-(\d+))?/?(?:["?#]|$)`, regexp.QuoteMeta(product)))
	}

	bestByMinor := make(map[string]semverInfo)
	var overallBest *semverInfo

	var walkLinks func(*html.Node)
	walkLinks = func(n *html.Node) {
		if n.Type == html.ElementNode && strings.EqualFold(n.Data, "a") {
			href := getAttr(n, "href")
			if m := slugRe.FindStringSubmatch(href); m != nil {
				maj, _ := strconv.Atoi(m[1])
				min, _ := strconv.Atoi(m[2])
				pat := -1
				raw := fmt.Sprintf("%d.%d", maj, min)

				if len(m) > 3 && m[3] != "" {
					pat, _ = strconv.Atoi(m[3])
					raw = fmt.Sprintf("%d.%d.%d", maj, min, pat)
				} else if product == "harvester" || product == "longhorn" {
					raw = fmt.Sprintf("%d.%d.x", maj, min)
				}

				minorKey := fmt.Sprintf("%d.%d", maj, min)
				cand := semverInfo{maj: maj, min: min, pat: pat, raw: raw}

				if cur, exists := bestByMinor[minorKey]; !exists || cand.pat > cur.pat {
					bestByMinor[minorKey] = cand
				}

				if overallBest == nil ||
					cand.maj > overallBest.maj ||
					(cand.maj == overallBest.maj && cand.min > overallBest.min) ||
					(cand.maj == overallBest.maj && cand.min == overallBest.min && cand.pat > overallBest.pat) {
					best := cand
					overallBest = &best
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walkLinks(c)
		}
	}
	walkLinks(doc)

	if overallBest == nil {
		return "", nil, fmt.Errorf("no valid version links found on %s", indexURL)
	}

	latestByMinor = make(map[string]string, len(bestByMinor))
	for k, v := range bestByMinor {
		latestByMinor[k] = v.raw
	}

	return overallBest.raw, latestByMinor, nil
}

func fetchLatestPatches(client *http.Client, product string) (map[string]any, bool) {
	url := productURLs[product] + "/"
	latest, byMinor, err := discoverProductVersions(client, product)
	if err != nil {
		return map[string]any{
			"product":    product,
			"error":      err.Error(),
			"source_url": url,
		}, true
	}

	// Sort keys cleanly for readable output
	keys := make([]string, 0, len(byMinor))
	for k := range byMinor {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	sortedMap := make(map[string]string, len(keys))
	for _, k := range keys {
		sortedMap[k] = byMinor[k]
	}

	return map[string]any{
		"product":        product,
		"latest":         latest,
		"latest_patches": sortedMap,
		"source_url":     url,
	}, false
}

// ---------------------------------------------------------------------------
// HTML Matrix Parser (with rowspan/colspan expansion)
// ---------------------------------------------------------------------------

type TableSection struct {
	Section string
	Rows    []map[string]string
}

type TextLine struct {
	Section string
	Line    string
}

type MatrixData struct {
	PageTitle string
	Sections  []TableSection
	TextLines []TextLine
}

type rawCell struct {
	text    string
	rowspan int
	colspan int
}

var spaceRe = regexp.MustCompile(`\s+`)

func cleanText(s string) string {
	s = strings.ReplaceAll(s, "\u00a0", " ")
	return strings.TrimSpace(spaceRe.ReplaceAllString(s, " "))
}

func getAttr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

func extractNodeText(n *html.Node, buf *strings.Builder) {
	if n.Type == html.ElementNode {
		tag := strings.ToLower(n.Data)
		if tag == "sup" || tag == "script" || tag == "style" {
			return
		}
		if tag == "br" || tag == "li" || tag == "p" {
			buf.WriteByte(' ')
		}
	}
	if n.Type == html.TextNode {
		buf.WriteString(n.Data)
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		extractNodeText(c, buf)
	}
}

func nodeText(n *html.Node) string {
	var buf strings.Builder
	extractNodeText(n, &buf)
	return cleanText(buf.String())
}

func parseHTMLMatrix(r io.Reader) (*MatrixData, error) {
	doc, err := html.Parse(r)
	if err != nil {
		return nil, err
	}

	data := &MatrixData{}
	currentHeading := "General"

	var walk func(*html.Node, bool)
	walk = func(n *html.Node, inTable bool) {
		if n.Type == html.ElementNode {
			tag := strings.ToLower(n.Data)
			switch tag {
			case "h1", "h2", "h3", "h4":
				if !inTable {
					txt := nodeText(n)
					if txt != "" {
						if tag == "h1" && data.PageTitle == "" {
							data.PageTitle = txt
						}
						currentHeading = txt
					}
				}
				return
			case "table":
				sec := parseTable(n, currentHeading)
				if len(sec.Rows) > 0 {
					data.Sections = append(data.Sections, sec)
				}
				return
			case "p", "li":
				if !inTable {
					txt := nodeText(n)
					if txt != "" {
						data.TextLines = append(data.TextLines, TextLine{
							Section: currentHeading,
							Line:    txt,
						})
					}
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c, inTable)
		}
	}

	walk(doc, false)
	return data, nil
}

func parseTable(tableNode *html.Node, heading string) TableSection {
	var rawRows [][]rawCell

	var findTR func(*html.Node)
	findTR = func(n *html.Node) {
		if n.Type == html.ElementNode {
			tag := strings.ToLower(n.Data)
			if tag == "table" && n != tableNode {
				return
			}
			if tag == "tr" {
				var row []rawCell
				var findCells func(*html.Node)
				findCells = func(cn *html.Node) {
					if cn.Type == html.ElementNode {
						ctag := strings.ToLower(cn.Data)
						if ctag == "th" || ctag == "td" {
							rs, _ := strconv.Atoi(getAttr(cn, "rowspan"))
							if rs < 1 {
								rs = 1
							}
							cs, _ := strconv.Atoi(getAttr(cn, "colspan"))
							if cs < 1 {
								cs = 1
							}
							row = append(row, rawCell{
								text:    nodeText(cn),
								rowspan: rs,
								colspan: cs,
							})
							return
						}
					}
					for cc := cn.FirstChild; cc != nil; cc = cc.NextSibling {
						findCells(cc)
					}
				}
				findCells(n)

				hasContent := false
				for _, c := range row {
					if c.text != "" {
						hasContent = true
						break
					}
				}
				if hasContent {
					rawRows = append(rawRows, row)
				}
				return
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			findTR(c)
		}
	}
	findTR(tableNode)

	type coord struct{ r, c int }
	spans := make(map[coord]string)
	var grid [][]string

	for rIdx, row := range rawRows {
		var outRow []string
		cIdx := 0
		for _, cell := range row {
			for {
				if val, ok := spans[coord{rIdx, cIdx}]; ok {
					outRow = append(outRow, val)
					delete(spans, coord{rIdx, cIdx})
					cIdx++
				} else {
					break
				}
			}
			for dc := 0; dc < cell.colspan; dc++ {
				outRow = append(outRow, cell.text)
				for dr := 1; dr < cell.rowspan; dr++ {
					spans[coord{rIdx + dr, cIdx + dc}] = cell.text
				}
			}
			cIdx += cell.colspan
		}
		for {
			if val, ok := spans[coord{rIdx, cIdx}]; ok {
				outRow = append(outRow, val)
				delete(spans, coord{rIdx, cIdx})
				cIdx++
			} else {
				break
			}
		}
		grid = append(grid, outRow)
	}

	if len(grid) < 2 {
		return TableSection{Section: heading}
	}

	rawHeaders := grid[0]
	headers := make([]string, len(rawHeaders))
	seen := make(map[string]int)
	for i, h := range rawHeaders {
		key := h
		if key == "" {
			key = fmt.Sprintf("column_%d", i+1)
		}
		seen[key]++
		if seen[key] > 1 {
			key = fmt.Sprintf("%s_%d", key, seen[key])
		}
		headers[i] = key
	}

	var rows []map[string]string
	for _, r := range grid[1:] {
		rowMap := make(map[string]string, len(headers))
		for i, h := range headers {
			if i < len(r) {
				rowMap[h] = r[i]
			} else {
				rowMap[h] = ""
			}
		}
		rows = append(rows, rowMap)
	}

	return TableSection{Section: heading, Rows: rows}
}

// ---------------------------------------------------------------------------
// Section & Field Helpers
// ---------------------------------------------------------------------------

func findSections(tables []TableSection, patterns []*regexp.Regexp, exclude []*regexp.Regexp) []TableSection {
	var matched []TableSection
	for _, tbl := range tables {
		inc := false
		for _, pat := range patterns {
			if pat.MatchString(tbl.Section) {
				inc = true
				break
			}
		}
		if !inc {
			continue
		}
		exc := false
		for _, ex := range exclude {
			if ex.MatchString(tbl.Section) {
				exc = true
				break
			}
		}
		if !exc {
			matched = append(matched, tbl)
		}
	}
	return matched
}

func compileAll(pats ...string) []*regexp.Regexp {
	out := make([]*regexp.Regexp, len(pats))
	for i, p := range pats {
		out[i] = regexp.MustCompile("(?i)" + p)
	}
	return out
}

func normalizeOSTable(rows []map[string]string) map[string][]string {
	osMap := make(map[string][]string)
	for _, row := range rows {
		var osName, osVer string
		for k, v := range row {
			kl := strings.ToLower(strings.TrimSpace(k))
			switch kl {
			case "os", "operating system", "os family":
				osName = strings.TrimSpace(v)
			case "os version", "version", "versions", "verified versions":
				osVer = strings.TrimSpace(v)
			}
		}
		if osName == "" {
			continue
		}
		lowerName := strings.ToLower(osName)
		if lowerName == "os" || lowerName == "operating system" || lowerName == "os family" {
			continue
		}
		if _, exists := osMap[osName]; !exists {
			osMap[osName] = []string{}
		}
		if osVer != "" && !contains(osMap[osName], osVer) {
			osMap[osName] = append(osMap[osName], osVer)
		}
	}
	return osMap
}

func contains(slice []string, item string) bool {
	for _, s := range slice {
		if s == item {
			return true
		}
	}
	return false
}

func collapseSections(matches []TableSection) any {
	if len(matches) == 0 {
		return []map[string]string{}
	}
	if len(matches) == 1 {
		return matches[0].Rows
	}
	grouped := make(map[string][]map[string]string, len(matches))
	for _, m := range matches {
		grouped[m.Section] = m.Rows
	}
	return grouped
}

// ---------------------------------------------------------------------------
// Product-Specific Extractors
// ---------------------------------------------------------------------------

var (
	semverRe   = regexp.MustCompile(`v\d+\.\d+\.\d+`)
	minorVerRe = regexp.MustCompile(`(?i)v\d+\.\d+(?:\.\d+|\.x)?`)
	k8sMinorRe = regexp.MustCompile(`v\d+\.\d+`)
)

func extractRancher(m *MatrixData, selected map[string]bool, out *MatrixOutput) {
	out.Version = m.PageTitle
	if match := semverRe.FindString(m.PageTitle); match != "" {
		out.Version = match
	}

	if selected["A"] || selected["k"] {
		matches := findSections(
			m.Sections,
			compileAll(`Supported Kubernetes`, `Kubernetes Platforms`),
			compileAll(`OS`, `Operating System`, `Provisioned Through Rancher`, `Windows`),
		)
		k8s := &K8sRange{}
		if len(matches) > 0 {
			for _, row := range matches[0].Rows {
				var lowest, highest string
				for k, v := range row {
					kl := strings.ToLower(k)
					if strings.Contains(kl, "lowest") {
						lowest = v
					} else if strings.Contains(kl, "highest") {
						highest = v
					}
				}
				lowM := k8sMinorRe.FindString(lowest)
				highM := k8sMinorRe.FindString(highest)
				if lowM != "" && highM != "" {
					k8s.Lowest = lowM
					k8s.Highest = highM
					break
				}
			}
		}
		out.Kubernetes = k8s
	}

	if selected["A"] || selected["o"] {
		osResult := map[string][]string{}
		for _, pat := range []string{
			`RKE2 Provisioned Through Rancher`,
			`K3s Provisioned Through Rancher`,
			`Provisioned Through Rancher`,
		} {
			matches := findSections(m.Sections, compileAll(pat), nil)
			if len(matches) > 0 {
				osResult = normalizeOSTable(matches[0].Rows)
				break
			}
		}
		out.OS = osResult
	}

	if selected["A"] || selected["f"] {
		matches := findSections(m.Sections, compileAll(`Continuous Delivery`, `Fleet`), nil)
		out.Fleet = collapseSections(matches)
	}

	if selected["A"] || selected["l"] {
		matches := findSections(m.Sections, compileAll(`Longhorn`, `SUSE Storage`), nil)
		out.Longhorn = collapseSections(matches)
	}

	if selected["A"] || selected["t"] {
		matches := findSections(m.Sections, compileAll(`Infrastructure as Code`, `Terraform`), nil)
		iac := []IaCEntry{}
		for _, tbl := range matches {
			for _, row := range tbl.Rows {
				lr := make(map[string]string, len(row))
				for k, v := range row {
					lr[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
				}
				provider := lr["provider"]
				if provider == "" {
					provider = "Terraform"
				}
				provVer := firstNonEmpty(lr["provider version"], lr["terraform version"])
				r2Ver := firstNonEmpty(
					lr["version"],
					lr["terraform rancher2 provider"],
					lr["rancher2 provider"],
					lr["rancher2 provider version"],
				)
				if r2Ver == "" {
					var vals []string
					for _, v := range row {
						if tv := strings.TrimSpace(v); tv != "" {
							vals = append(vals, tv)
						}
					}
					if len(vals) == 1 {
						r2Ver = vals[0]
					} else if len(vals) >= 2 && provVer == "" {
						provVer, r2Ver = vals[0], vals[1]
					}
				}
				if provVer != "" || r2Ver != "" {
					iac = append(iac, IaCEntry{
						Provider:                provider,
						ProviderVersion:         provVer,
						Rancher2ProviderVersion: r2Ver,
					})
				}
			}
		}
		out.InfrastructureAsCode = iac
	}

	if selected["A"] || selected["v"] {
		matches := findSections(m.Sections, compileAll(`Virtual Cluster`), nil)
		out.VirtualCluster = collapseSections(matches)
	}

	if selected["A"] || selected["i"] {
		matches := findSections(m.Sections, compileAll(`Rancher AI`, `\bAI\b`), nil)
		out.AI = collapseSections(matches)
	}

	if selected["A"] || selected["a"] {
		matches := findSections(m.Sections, compileAll(`Rancher Apps`, `Apps & Marketplace`, `\bApps\b`), nil)
		out.Apps = collapseSections(matches)
	}
}

func extractHarvester(m *MatrixData, selected map[string]bool, out *MatrixOutput) {
	out.Version = m.PageTitle
	if match := minorVerRe.FindString(m.PageTitle); match != "" {
		out.Version = match
	}

	if selected["A"] || selected["r"] {
		matches := findSections(m.Sections, compileAll(`Harvester & Rancher`, `Rancher Support Matrix`), nil)
		out.Rancher = collapseSections(matches)
	}
	if selected["A"] || selected["k"] {
		matches := findSections(m.Sections, compileAll(`Harvester & Rancher`, `Node Driver`), nil)
		out.HarvesterK8s = collapseSections(matches)
	}
	if selected["A"] || selected["u"] {
		matches := findSections(m.Sections, compileAll(`Harvester v\d+`, `Upgrade`), nil)
		out.UpgradePaths = collapseSections(matches)
	}
	if selected["A"] || selected["c"] {
		matches := findSections(m.Sections, compileAll(`CCM & CSI`), nil)
		out.CCMCSI = collapseSections(matches)
	}
	if selected["A"] || selected["e"] {
		matches := findSections(m.Sections, compileAll(`UI Extension`), nil)
		out.UIExtension = collapseSections(matches)
	}
	if selected["A"] || selected["o"] {
		matches := findSections(m.Sections, compileAll(`Guest Operating System`), nil)
		if len(matches) > 0 {
			out.GuestOS = normalizeOSTable(matches[0].Rows)
		} else {
			out.GuestOS = map[string][]string{}
		}
	}
}

func extractDistro(m *MatrixData, selected map[string]bool, distro string, out *MatrixOutput) {
	out.Version = m.PageTitle
	if match := k8sMinorRe.FindString(m.PageTitle); match != "" {
		out.Version = match
	}

	var osTables []TableSection
	var nonOSTables []TableSection
	for _, tbl := range m.Sections {
		isOS := false
		if len(tbl.Rows) > 0 {
			for k := range tbl.Rows[0] {
				if strings.EqualFold(strings.TrimSpace(k), "os") {
					isOS = true
					break
				}
			}
		}
		if isOS {
			osTables = append(osTables, tbl)
		} else {
			nonOSTables = append(nonOSTables, tbl)
		}
	}

	if selected["A"] || selected["o"] {
		if len(osTables) > 0 {
			out.OS = normalizeOSTable(osTables[0].Rows)
		} else {
			out.OS = map[string][]string{}
		}
	}

	if selected["A"] || selected["c"] {
		validKeys := map[string]bool{
			"kubernetes":        true,
			distro + " version": true,
			"containerd":        true,
			"etcd":              true,
			"runc":              true,
			"metrics-server":    true,
			"coredns":           true,
			"ingress-nginx":     true,
			"helm-controller":   true,
			"cni":               true,
			"flannel":           true,
			"traefik":           true,
		}

		components := make(map[string]any)
		for _, tl := range m.TextLines {
			if len(tl.Line) >= 120 || !strings.Contains(tl.Line, ":") {
				continue
			}
			parts := strings.SplitN(tl.Line, ":", 2)
			kClean := strings.TrimSpace(parts[0])
			vClean := strings.TrimSpace(parts[1])
			if validKeys[strings.ToLower(kClean)] && vClean != "" {
				normKey := strings.NewReplacer(" ", "_", "-", "_").Replace(strings.ToLower(kClean))
				if existing, ok := components[normKey]; ok {
					switch prev := existing.(type) {
					case string:
						if prev != vClean {
							components[normKey] = []string{prev, vClean}
						}
					case []string:
						if !contains(prev, vClean) {
							components[normKey] = append(prev, vClean)
						}
					}
				} else {
					components[normKey] = vClean
				}
			}
		}

		if len(nonOSTables) > 0 {
			tblMap := make(map[string][]map[string]string, len(nonOSTables))
			for _, t := range nonOSTables {
				tblMap[t.Section] = t.Rows
			}
			components["tables"] = tblMap
		}

		out.Components = components
	}
}

func extractLonghorn(m *MatrixData, selected map[string]bool, out *MatrixOutput) {
	out.Version = m.PageTitle
	if match := minorVerRe.FindString(m.PageTitle); match != "" {
		out.Version = match
	}

	if selected["A"] || selected["r"] {
		matches := findSections(m.Sections, compileAll(`Longhorn & Rancher`, `SUSE Storage & Rancher`), nil)
		if len(matches) > 0 {
			out.Rancher = matches[0].Rows
		} else {
			out.Rancher = []map[string]string{}
		}
	}
	if selected["A"] || selected["o"] {
		matches := findSections(m.Sections, compileAll(`Verified Operating Systems`, `Operating Systems`), nil)
		if len(matches) > 0 {
			out.OS = normalizeOSTable(matches[0].Rows)
		} else {
			out.OS = map[string][]string{}
		}
	}
	if selected["A"] || selected["u"] {
		matches := findSections(m.Sections, compileAll(`Longhorn v\d+`, `SUSE Storage v\d+`, `Upgrade`), nil)
		if len(matches) > 0 {
			out.UpgradePaths = matches[0].Rows
		} else {
			out.UpgradePaths = []map[string]string{}
		}
	}
	if selected["A"] || selected["h"] {
		matches := findSections(m.Sections, compileAll(`Hardware Requirements`), nil)
		if len(matches) > 0 {
			out.Hardware = matches[0].Rows
		} else {
			out.Hardware = []map[string]string{}
		}
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// HTTP Fetch & URL Builder
// ---------------------------------------------------------------------------

func buildURL(client *http.Client, product, verStr string) (string, error) {
	base := productURLs[product]
	v := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(verStr), "v"))

	// Dynamically discover the true latest version from the index navigation
	// instead of relying on SUSE's root Cloudflare redirect.
	if v == "" || v == "latest" {
		latest, _, err := discoverProductVersions(client, product)
		if err != nil {
			return base + "/", err
		}
		v = latest
	}

	parts := strings.Split(v, ".")
	var slug string
	switch product {
	case "rancher":
		slug = "rancher-v" + strings.Join(parts, "-")
	case "harvester", "longhorn":
		minor := "0"
		if len(parts) > 1 {
			minor = parts[1]
		}
		slug = fmt.Sprintf("%s-v%s-%s-x", product, parts[0], minor)
	case "rke2", "k3s":
		minor := "0"
		if len(parts) > 1 {
			minor = parts[1]
		}
		slug = fmt.Sprintf("%s-v%s-%s", product, parts[0], minor)
	default:
		slug = product + "-v" + strings.Join(parts, "-")
	}
	return fmt.Sprintf("%s/%s/", base, slug), nil
}

func fetchProductVersion(client *http.Client, product, verStr string, selected map[string]bool) (MatrixOutput, bool) {
	url, err := buildURL(client, product, verStr)
	out := MatrixOutput{
		Product:   product,
		SourceURL: url,
	}
	if err != nil {
		out.RequestedVersion = verStr
		out.Error = err.Error()
		return out, true
	}

	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		out.RequestedVersion = verStr
		out.Error = err.Error()
		return out, true
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")

	resp, err := client.Do(req)
	if err != nil {
		out.RequestedVersion = verStr
		out.Error = err.Error()
		return out, true
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		out.RequestedVersion = verStr
		out.Error = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, resp.Status)
		return out, true
	}

	parsed, err := parseHTMLMatrix(resp.Body)
	if err != nil {
		out.RequestedVersion = verStr
		out.Error = err.Error()
		return out, true
	}

	switch product {
	case "rancher":
		extractRancher(parsed, selected, &out)
	case "harvester":
		extractHarvester(parsed, selected, &out)
	case "rke2", "k3s":
		extractDistro(parsed, selected, product, &out)
	case "longhorn":
		extractLonghorn(parsed, selected, &out)
	}

	return out, false
}

// ---------------------------------------------------------------------------
// CLI Flag Parsing (supports versions before or after flags)
// ---------------------------------------------------------------------------

func printMainUsage() {
	fmt.Fprintf(os.Stderr, `Usage: get-comp <product> [VERSION...] [flags]
       get-comp versions [product]

Products:
  rancher     SUSE Rancher support matrix (e.g., get-comp rancher -k -o -t)
  harvester   SUSE Harvester support matrix (e.g., get-comp harvester -r -u -c)
  rke2        RKE2 support matrix (e.g., get-comp rke2 -o -c)
  k3s         K3s support matrix (e.g., get-comp k3s -o -c)
  longhorn    Longhorn / SUSE Storage support matrix (e.g., get-comp longhorn -o -u)
  versions    List latest patch versions per minor release (e.g., get-comp versions rancher)
`)
}

func separateVersionsAndFlags(args []string) (versions []string, flagArgs []string) {
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			flagArgs = append(flagArgs, a)
		} else {
			versions = append(versions, a)
		}
	}
	if len(versions) == 0 {
		versions = []string{"latest"}
	}
	return versions, flagArgs
}

func main() {
	if len(os.Args) < 2 {
		printMainUsage()
		os.Exit(1)
	}

	product := strings.ToLower(os.Args[1])
	if product == "-h" || product == "--help" || product == "help" {
		printMainUsage()
		os.Exit(0)
	}

	client := &http.Client{Timeout: 30 * time.Second}

	// 'versions' subcommand to list latest patch per minor branch
	if product == "versions" {
		targetProd := "rancher"
		if len(os.Args) > 2 && !strings.HasPrefix(os.Args[2], "-") {
			targetProd = strings.ToLower(os.Args[2])
		}
		if _, ok := productURLs[targetProd]; !ok {
			fmt.Fprintf(os.Stderr, "Unknown product: %q\n\n", targetProd)
			printMainUsage()
			os.Exit(1)
		}
		res, failed := fetchLatestPatches(client, targetProd)
		enc := json.NewEncoder(os.Stdout)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		_ = enc.Encode(res)
		if failed {
			os.Exit(1)
		}
		return
	}

	if _, ok := productURLs[product]; !ok {
		fmt.Fprintf(os.Stderr, "Unknown product: %q\n\n", product)
		printMainUsage()
		os.Exit(1)
	}

	versions, flagArgs := separateVersionsAndFlags(os.Args[2:])
	fs := flag.NewFlagSet("get-comp "+product, flag.ExitOnError)

	var all, compact bool
	fs.BoolVar(&all, "A", false, "Get all data (default if no component flags given)")
	fs.BoolVar(&all, "all", false, "Get all data")
	fs.BoolVar(&compact, "compact", false, "Output single-line compact JSON")

	var k8s, osFlag, fleet, longhornFlag, tf, virt, ai, apps bool
	var rancherFlag, upgrades, ccm, ext, hw bool

	switch product {
	case "rancher":
		fs.BoolVar(&k8s, "k", false, "Supported Kubernetes lowest & highest versions")
		fs.BoolVar(&k8s, "k8s", false, "Supported Kubernetes lowest & highest versions")
		fs.BoolVar(&osFlag, "o", false, "Supported OS names & versions")
		fs.BoolVar(&osFlag, "os", false, "Supported OS names & versions")
		fs.BoolVar(&fleet, "f", false, "Supported Fleet version")
		fs.BoolVar(&fleet, "fleet", false, "Supported Fleet version")
		fs.BoolVar(&longhornFlag, "l", false, "Supported Longhorn / SUSE Storage version")
		fs.BoolVar(&longhornFlag, "longhorn", false, "Supported Longhorn / SUSE Storage version")
		fs.BoolVar(&tf, "t", false, "Supported Terraform / IaC version")
		fs.BoolVar(&tf, "terraform", false, "Supported Terraform / IaC version")
		fs.BoolVar(&tf, "iac", false, "Supported Terraform / IaC version")
		fs.BoolVar(&virt, "v", false, "Supported Virtual Cluster version")
		fs.BoolVar(&virt, "virtual", false, "Supported Virtual Cluster version")
		fs.BoolVar(&ai, "i", false, "Supported AI version")
		fs.BoolVar(&ai, "ai", false, "Supported AI version")
		fs.BoolVar(&apps, "a", false, "Rancher App versions")
		fs.BoolVar(&apps, "apps", false, "Rancher App versions")
	case "harvester":
		fs.BoolVar(&rancherFlag, "r", false, "Compatible Rancher & Node Driver K8s versions")
		fs.BoolVar(&rancherFlag, "rancher", false, "Compatible Rancher & Node Driver K8s versions")
		fs.BoolVar(&k8s, "k", false, "Node Driver supported Kubernetes versions")
		fs.BoolVar(&k8s, "k8s", false, "Node Driver supported Kubernetes versions")
		fs.BoolVar(&upgrades, "u", false, "Supported Harvester upgrade paths")
		fs.BoolVar(&upgrades, "upgrades", false, "Supported Harvester upgrade paths")
		fs.BoolVar(&ccm, "c", false, "Harvester CCM & CSI driver compatibility")
		fs.BoolVar(&ccm, "ccm", false, "Harvester CCM & CSI driver compatibility")
		fs.BoolVar(&ext, "e", false, "Harvester UI Extension versions")
		fs.BoolVar(&ext, "extension", false, "Harvester UI Extension versions")
		fs.BoolVar(&osFlag, "o", false, "Supported Guest OS versions")
		fs.BoolVar(&osFlag, "os", false, "Supported Guest OS versions")
	case "rke2", "k3s":
		fs.BoolVar(&osFlag, "o", false, "Supported OS names & versions")
		fs.BoolVar(&osFlag, "os", false, "Supported OS names & versions")
		fs.BoolVar(&ccm, "c", false, "Bundled component versions (Containerd, Etcd, CNI, etc.)")
		fs.BoolVar(&ccm, "components", false, "Bundled component versions (Containerd, Etcd, CNI, etc.)")
	case "longhorn":
		fs.BoolVar(&rancherFlag, "r", false, "Compatible Rancher versions")
		fs.BoolVar(&rancherFlag, "rancher", false, "Compatible Rancher versions")
		fs.BoolVar(&osFlag, "o", false, "Verified OS names & versions")
		fs.BoolVar(&osFlag, "os", false, "Verified OS names & versions")
		fs.BoolVar(&upgrades, "u", false, "Supported Longhorn upgrade paths")
		fs.BoolVar(&upgrades, "upgrades", false, "Supported Longhorn upgrade paths")
		fs.BoolVar(&hw, "H", false, "Minimum hardware requirements")
		fs.BoolVar(&hw, "hardware", false, "Minimum hardware requirements")
	}

	_ = fs.Parse(flagArgs)

	selected := make(map[string]bool)
	if all {
		selected["A"] = true
	}
	if k8s {
		selected["k"] = true
	}
	if osFlag {
		selected["o"] = true
	}
	if fleet {
		selected["f"] = true
	}
	if longhornFlag {
		selected["l"] = true
	}
	if tf {
		selected["t"] = true
	}
	if virt {
		selected["v"] = true
	}
	if ai {
		selected["i"] = true
	}
	if apps {
		selected["a"] = true
	}
	if rancherFlag {
		selected["r"] = true
	}
	if upgrades {
		selected["u"] = true
	}
	if ccm {
		selected["c"] = true
	}
	if ext {
		selected["e"] = true
	}
	if hw {
		selected["h"] = true
	}
	if len(selected) == 0 {
		selected["A"] = true
	}

results := make([]MatrixOutput, len(versions))
	var wg sync.WaitGroup
	var mu sync.Mutex
	hasError := false

	for idx, v := range versions {
		wg.Add(1)
		go func(i int, ver string) {
			defer wg.Done()
			data, failed := fetchProductVersion(client, product, ver, selected)
			results[i] = data
			if failed {
				mu.Lock()
				hasError = true
				mu.Unlock()
			}
		}(idx, v)
	}
	wg.Wait()

	var payload any = results
	if len(results) == 1 {
		payload = results[0]
	}

	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	if !compact {
		enc.SetIndent("", "  ")
	}
	if err := enc.Encode(payload); err != nil {
		fmt.Fprintf(os.Stderr, "JSON encode error: %v\n", err)
		os.Exit(1)
	}

	if hasError {
		os.Exit(1)
	}
}
