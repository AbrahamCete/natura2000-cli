# natura2000-cli

Standalone, zero-dependency Go CLI and read-only stdio MCP server for querying Spain's **Red Natura 2000** (1,862 LIC/ZEC/ZEPA sites) and **Espacios Naturales Protegidos** (1,934 ENP protected areas including National Parks) via the official MITECO **Inventario Español del Patrimonio Natural y de la Biodiversidad (IEPNB)** GeoServer WFS 2.0.0 JSON endpoints (**CC BY 4.0** by default; see [IEPNB reuse notice](https://iepnb.gob.es/aviso-legal)).

## Features

- **Zero external dependencies**: Go 1.24 standard library only, self-contained `CGO_ENABLED=0` binaries with embedded `time/tzdata`.
- **Keyless & read-only**: HTTP `GET` only; no accounts, API keys, cookies, browser sessions, or local state files.
- **JSON-first CLI**: deterministic JSON output on data commands and `version`, plain text on `help`, terminal-safe `--human` output (strips ANSI CSI/OSC, C1 controls, and BiDi overrides) with source/license attribution and visible local-test banners, and stable exit codes (`0`, `1`, `2`, `3`).
- **Hardened stdio MCP server** (`natura2000 mcp`): 5 strictly read-only tools (`readOnlyHint: true`, `destructiveHint: false`, `idempotentHint: true`, `openWorldHint: true`), compact JSON with 2 MiB per-frame and 8 MiB queue byte caps, ID reservation held through stdout write completion for all correlated replies, `id: null` collision reporting, bounded network-tool pacing with shared `429`/`403` cooldown, and single-pass duplicate-key / unpaired UTF-16 surrogate / depth-64 / hybrid-envelope checks.
- **Honest data handling**: explicit non-geometry `propertyName` projections returning normalized attribute extracts (excluding multi-megabyte polygons and GeoServer Java array serialization fields `list_ids_ccaa`, `list_normas`); optional numeric and boolean fields remain omitted rather than coerced to `0` or `false`; explicit screening fields: top-level `has_protected_matches` (`true`/`false`/`null`), top-level `matched_layer_count` (`0`–`2` count of layers with positive evidence), and per-layer `layers[].in_protected_bbox_matches` (`true`/`false`/`null` when truncated or `numberMatched` is omitted).

## Installation

Build from source (Go 1.24+):

```bash
CGO_ENABLED=0 go build -o natura2000 ./cmd/natura2000
```

Or install directly:

```bash
go install github.com/AbrahamCete/natura2000-cli/cmd/natura2000@latest
```

## CLI Usage

```bash
# Screen a Spain WGS84 coordinate against both RN2000 and ENP concurrently
natura2000 check --lat 37.0000 --lon -6.4500 --tolerance-m 10 --human

# Search Red Natura 2000 sites (type: A/zepa, B/lic/zec, C/both; scope: terrestre/marino/mixto)
natura2000 rn2000 --query "Doñana" --type both
natura2000 rn2000 --type C --scope marine --limit 10 --human

# Search Espacios Naturales Protegidos (ENP)
natura2000 enp --designation "Parque Nacional" --human
natura2000 enp --query "Teide"

# Exact site code lookup (exits 3 on verified empty miss)
natura2000 site ES0000024
natura2000 site ES702001 --dataset enp --human

# List verified WFS layers offline
natura2000 layers --human

# Version & help
natura2000 version
natura2000 help check
```

### Exit Codes

| Code | Meaning |
| --- | --- |
| `0` | Success (including verified 0-match point screening or search queries) |
| `1` | Upstream, network, HTTP error, rate-limit (`403`/`429`), malformed/XML payload, or stdout write error |
| `2` | Invalid arguments, flags, CQL filters, coordinates, or invalid `NATURA2000_BASE_URL` |
| `3` | Site code not found on verified empty `site` lookup (`not_found`) |

## MCP Server

Run the strictly read-only JSON-RPC 2.0 MCP server over stdin/stdout:

```json
{
  "command": "natura2000",
  "args": ["mcp"]
}
```

### Exposed Read-Only Tools

- `natura2000_check_point`: concurrent RN2000 + ENP WGS84 `CRS:84` bounding-box screening around `(lat, lon)` (`tolerance_m` 1..5000, default 10).
- `natura2000_search_rn2000`: search `RN2000:rn2000_2024` by optional `query`, `type`, `scope`, and `limit`.
- `natura2000_search_enp`: search `ENP:enp_2024` by optional `query`, `designation`, `scope`, and `limit`.
- `natura2000_get_site`: exact `id_ref` / `id_ref_es` lookup across `all`, `rn2000`, or `enp` (returns `isError: true` with `not_found` on verified miss).
- `natura2000_list_layers`: offline catalog of both supported WFS layers and license metadata.

## Data Sources, License, and Limitations

- **Source & License**: Ministerio para la Transición Ecológica y el Reto Demográfico (MITECO) — **Inventario Español del Patrimonio Natural y de la Biodiversidad ([IEPNB](https://iepnb.gob.es/ayuda))** (RN2000/ENP reference datasets are also published via MITECO's [Banco de Datos de la Naturaleza](https://www.miteco.gob.es/es/cartografia-y-sig/ide/descargas/biodiversidad/rn2000.html)). Outputs are normalized non-geometry extracts under **[CC BY 4.0](https://creativecommons.org/licenses/by/4.0/)** by default unless otherwise indicated in the [IEPNB reuse notice](https://iepnb.gob.es/aviso-legal).
- **Endpoints**:
  - `https://iepnb.gob.es/geoserver/RN2000/wfs` (`RN2000:rn2000_2024`, 1,862 sites)
  - `https://iepnb.gob.es/geoserver/ENP/wfs` (`ENP:enp_2024`, 1,934 protected areas)
- **Informational bbox screening only**: `check` executes GeoServer WFS `bbox` (`CRS:84`) queries using conservative WGS 84 ellipsoidal half-widths (`tolerance_m`), which evaluate bounding-box / spatial-index envelope overlap. A point outside an irregular MultiPolygon's actual boundary (for example, central Madrid overlapping the bounding envelope of a southeast Madrid site) can still match by envelope. Results are **not** a legal protected-area boundary certificate; verify exact boundaries on the official MITECO IEPNB viewer or with the competent environmental authority.
- **Coordinate bounds**: validated with exact `*big.Rat` decimal arithmetic against Spain WGS84 bounds (`lat [26, 45]`, `lon [-20, 6]`), covering Mainland Spain, Balearic Islands, Canary Islands, Ceuta, and Melilla, with automatic swapped lat/lon detection.
- **Transport & environment variables**:
  - Standard `HTTP_PROXY` / `HTTPS_PROXY` variables are honored for upstream requests to `iepnb.gob.es`.
  - `NATURA2000_BASE_URL` is restricted strictly to local testing against ASCII `localhost` or loopback IPs (`127.0.0.1`, `[::1]`); explicit blank/whitespace values fail closed with exit `2`, loopback overrides bypass `HTTP(S)_PROXY` with a loopback-only dialer, `source.local_test_override` is marked `true`, and `--human` output displays a `LOCAL TEST DATA` notice.
  - `NATURA2000_LIVE=1` enables live integration tests against `iepnb.gob.es` (`NATURA2000_LIVE=1 go test -v -count=1 -run TestLive ./...`).
  - TLS verification is never disabled, redirects enforce strict same-origin + canonical unescaped path + exact WFS KVP query parity, `403`/`429`/`500`/`502`/`504` and permanent TLS/compression errors perform zero retries, and `503` permits at most one bounded retry when `Retry-After` is absent or a single unambiguous value `<= 5s` (a present blank, conflicting, unparseable, or `> 5s` `Retry-After` fails closed with zero retries).

## License

MIT — see [LICENSE](LICENSE).
