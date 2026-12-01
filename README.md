# SUSE Support Matrix CLI (`get-comp`)

A fast, concurrent Go CLI tool for querying and parsing official **SUSE Rancher**, **Longhorn**, and **SUSE Harvester** support matrices directly into structured JSON.

> Developed as part of **openSUSE Hack Week 26** — [Rancher Upgrade Planner Project](https://hackweek.opensuse.org/projects/rancher-upgrade-planner).

---

## Features

- **Live Version Discovery:** Automatically crawls the SUSE support matrix index to discover all published versions and the latest patch per minor release branch.
- **Concurrent Matrix Fetching:** Fetches and parses multiple product versions in parallel while preserving input ordering.
- **Span-Aware HTML Table Parser:** Accurately resolves complex `rowspan` and `colspan` matrix tables into clean JSON objects.
- **Selective Section Filtering:** Query only the compatibility sections you need (`kubernetes`, `os`, `longhorn`, `apps`, etc.) or output the full matrix.

---

## Installation

### Download Pre-Built Binary
Download the latest binary for Linux, macOS, or Windows from the [Releases](../../releases) page:

```bash
chmod +x get-comp-linux-amd64
sudo mv get-comp-linux-amd64 /usr/local/bin/get-comp
```

### Build from Source
Requires Go 1.22+:

```bash
git clone https://github.com/<YOUR_USERNAME>/get-comp.git
cd get-comp
go build -ldflags="-s -w" -o get-comp .
```

---

## Usage

### Discover Published Versions
List the latest overall version and the latest patch for every published minor branch:

```bash
./get-comp versions rancher
```

### Query Product Compatibility
Fetch compatibility data for one or more versions of `rancher`, `longhorn`, or `harvester`:

```bash
./get-comp <product> <version...> [flags]
```

### Common Flags

| Flag | Description |
| :--- | :--- |
| `-k` | Include supported Kubernetes versions |
| `-o` | Include supported Operating Systems |
| `-l` | Include Longhorn compatibility |
| `-a` | Include Rancher Apps & Marketplace versions |
| `--compact` | Output single-line compact JSON |

---

## Examples

**Query Kubernetes, OS, Longhorn, and Apps support for Rancher `2.15.4`:**
```bash
./get-comp rancher 2.15.4 -k -o -l -a
```

**Query multiple Rancher versions concurrently in a single call:**
```bash
./get-comp rancher 2.11.5 2.12.4 2.13.3 2.14.8 2.15.4 -k -l -a
```

**Query Longhorn compatibility matrix:**
```bash
./get-comp longhorn 1.8.1 -k -o
```