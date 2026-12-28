# natura2000-cli

Standalone, zero-dependency Go CLI and read-only stdio MCP server for querying Spain's **Red Natura 2000** (1,862 LIC/ZEC/ZEPA sites) and **Espacios Naturales Protegidos** (1,934 ENP protected areas including National Parks), plus its **forests, drove roads, wetlands, international designations, and forest inventory**, via the official MITECO **Inventario Español del Patrimonio Natural y de la Biodiversidad (IEPNB)** GeoServer WFS 2.0.0 JSON endpoints (**CC BY 4.0** by default; see [IEPNB reuse notice](https://iepnb.gob.es/aviso-legal)).

## Features

- **Zero external dependencies**: Go 1.24 standard library only, self-contained `CGO_ENABLED=0` binaries with embedded `time/tzdata`.
- **Keyless & read-only**: HTTP `GET` only; no accounts, API keys, cookies, browser sessions, or local state files.
- **JSON-first CLI**: deterministic JSON output on data commands and `version`, plain text on `help`, terminal-safe `--human` output (strips ANSI CSI/OSC, C1 controls, and BiDi overrides) with source/license attribution and visible local-test banners, and stable exit codes (`0`, `1`, `2`, `3`).
- **Hardened stdio MCP server** (`natura2000 mcp`): 10 strictly read-only tools (`readOnlyHint: true`, `destructiveHint: false`, `idempotentHint: true`, `openWorldHint: true`), compact JSON with 2 MiB per-frame and 8 MiB queue byte caps, ID reservation held through stdout write completion for all correlated replies, `id: null` collision reporting, bounded network-tool pacing with shared `429`/`403` cooldown, and single-pass duplicate-key / unpaired UTF-16 surrogate / depth-64 / hybrid-envelope checks.
- **Honest data handling**: explicit non-geometry `propertyName` projections returning normalized attribute extracts (excluding multi-megabyte polygons and GeoServer Java array serialization fields `list_ids_ccaa`, `list_normas`); optional numeric and boolean fields remain omitted rather than coerced to `0` or `false`; explicit screening fields: top-level `has_protected_matches` (`true`/`false`/`null`), top-level `matched_layer_count` (`0`–`2` count of layers with positive evidence), and per-layer `layers[].in_protected_bbox_matches` (`true`/`false`/`null` when truncated or `numberMatched` is omitted).

| Command | Data | Records (2026-12-24) |
| --- | --- | --- |
| `check`, `rn2000`, `enp`, `site` | Red Natura 2000 and protected natural areas (ENP) | 1,862 / 1,934 |
| `forests` | Forest properties, including the public-utility catalogue (MUP) | 29,840 (16,627 MUP) |
| `vias` | Drove roads (vías pecuarias) of the general network (RGVP) | 33,056 |
| `inventory` | Fourth National Forest Inventory plots (IFN4) | 60,606 |
| `wetlands` | Spanish Wetland Inventory (IEZH) | 1,425 |
| `designations` | Ramsar sites, UNESCO biosphere reserves, UNESCO geoparks | 76 / 55 / 18 |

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

# Public-utility forests in Madrid owned by Rascafría (case and accents do not matter)
natura2000 forests --province Madrid --mup --owner rascafria
natura2000 forests --lat 40.8 --lon -3.97 --radius-m 2000

# Drove roads in one municipality, by INE code
natura2000 vias --municipality 47186 --type canada --human

# Wetlands, international designations, and forest inventory plots
natura2000 wetlands --region Andalucía --name dulce
natura2000 designations --type ramsar --region Extremadura
natura2000 inventory --province Madrid --species 21 --limit 5

# List verified WFS layers and their coverage offline
natura2000 layers --human

# Version & help
natura2000 version
natura2000 help check
```

The five forestry commands return pages of 20 records (`--limit`, up to 200). `number_matched` is the upstream total, `truncated` says whether more records exist, and `next_offset` is the `--offset` of the next page. When upstream reports no total, the first two are `null`. Run `natura2000 help <command>` for every filter.

### Exit Codes

| Code | Meaning |
| --- | --- |
| `0` | Success (including verified 0-match point screening or search queries) |
| `1` | Upstream, network, HTTP error, rate-limit (`403`/`429`), malformed/XML payload, or stdout write error |
| `2` | Invalid arguments, flags, CQL filters, coordinates, or invalid `NATURA2000_BASE_URL` |
| `3` | Site code not found on verified empty `site` lookup, or no forestry record has the requested `--code` (`not_found`) |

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
- `natura2000_list_layers`: offline catalog of the protected-area layers (`layers`) and the forestry layers with their coverage (`forestry`).
- `natura2000_search_forests`: forest properties and the public-utility catalogue.
- `natura2000_search_vias_pecuarias`: drove roads.
- `natura2000_search_wetlands`: Spanish Wetland Inventory.
- `natura2000_search_designations`: Ramsar sites, biosphere reserves, and geoparks.
- `natura2000_search_inventory`: IFN4 plots.

The five forestry tools take the same filters as their commands: exact `code`, point (`lat`, `lon`, `radius_m`), `limit`, `offset`, and the filters of each dataset.

## Reading the Forestry Data

- **Not a legal record.** Point filters compare bounding boxes, so a record may lie outside the radius. Check boundaries and ownership with the regional authority.
- **Absent means not recorded.** Blank upstream values are omitted. IEPNB stores a forest flag as 1 or nothing, and an unrecorded area as 0, so neither is shown as "no" or "0 ha". In inventory plots, a mean diameter or dominant height of 0 is omitted when the plot has trees; on treeless plots 0 is kept as a real value. Fuel model 0 means "not applicable" and is always omitted.
- **Coverage is uneven.** Drove roads cover 37 provinces, inventory plots 42 (none in Andalucía), and wetlands 10 autonomous communities. No match does not prove that nothing exists.
- **Codes.** Catalogue codes can repeat: one forest `code` may cover hundreds of properties, and `--code` returns all of them. `property_id` is unique, and `--code` accepts it too. Drove roads with the upstream placeholder `00000000000` are shown without a code. Municipality codes always have five digits here, although upstream drops the leading zero in drove roads. Some records in Burgos, Segovia, and other provinces use upstream codes that start with 53, which are accepted as they are. Inventory species are numeric IFN codes; upstream gives no names.
- **Places.** Province and region filters accept official INE forms such as `Coruña, A` and `Alicante/Alacant`. Island names work too, but only `forests` can narrow to one island; `vias` and `inventory` search its whole province and say so in a warning.
- **Dates.** `declared_on` corrects a time-zone shift in the upstream value. All dates observed are 31 December, so treat them as a year. Other dates are shown as upstream wrote them.
- **Units.** IFN4 values use the units in each field name. They are inferred from the published inventory, because the service does not state them.
- **No heavy geometries.** Polygons and lines are never downloaded. Inventory plots include their point coordinates.

## Data Sources, License, and Limitations

- **Source & License**: Ministerio para la Transición Ecológica y el Reto Demográfico (MITECO) — **Inventario Español del Patrimonio Natural y de la Biodiversidad ([IEPNB](https://iepnb.gob.es/ayuda))** (RN2000/ENP reference datasets are also published via MITECO's [Banco de Datos de la Naturaleza](https://www.miteco.gob.es/es/cartografia-y-sig/ide/descargas/biodiversidad/rn2000.html)). Outputs are normalized non-geometry extracts under **[CC BY 4.0](https://creativecommons.org/licenses/by/4.0/)** by default unless otherwise indicated in the [IEPNB reuse notice](https://iepnb.gob.es/aviso-legal).
- **Endpoints**:
  - `https://iepnb.gob.es/geoserver/RN2000/wfs` (`RN2000:rn2000_2024`, 1,862 sites)
  - `https://iepnb.gob.es/geoserver/ENP/wfs` (`ENP:enp_2024`, 1,934 protected areas)
  - `https://iepnb.gob.es/geoserver/wfs` (the seven forestry layers listed by `natura2000 layers`)
- **Informational bbox screening only**: `check` executes GeoServer WFS `bbox` (`CRS:84`) queries using conservative WGS 84 ellipsoidal half-widths (`tolerance_m`), which evaluate bounding-box / spatial-index envelope overlap. A point outside an irregular MultiPolygon's actual boundary (for example, central Madrid overlapping the bounding envelope of a southeast Madrid site) can still match by envelope. Results are **not** a legal protected-area boundary certificate; verify exact boundaries on the official MITECO IEPNB viewer or with the competent environmental authority.
- **Coordinate bounds**: validated with exact `*big.Rat` decimal arithmetic against Spain WGS84 bounds (`lat [26, 45]`, `lon [-20, 6]`), covering Mainland Spain, Balearic Islands, Canary Islands, Ceuta, and Melilla, with automatic swapped lat/lon detection.
- **Transport & environment variables**:
  - Standard `HTTP_PROXY` / `HTTPS_PROXY` variables are honored for upstream requests to `iepnb.gob.es`.
  - `NATURA2000_BASE_URL` is restricted strictly to local testing against ASCII `localhost` or loopback IPs (`127.0.0.1`, `[::1]`); explicit blank/whitespace values fail closed with exit `2`, loopback overrides bypass `HTTP(S)_PROXY` with a loopback-only dialer, `source.local_test_override` is marked `true` (`source.transport` is `local_loopback_override` in forestry results), and `--human` output displays a local-data notice.
  - `NATURA2000_LIVE=1` enables live integration tests against `iepnb.gob.es` (`NATURA2000_LIVE=1 go test -v -count=1 -run TestLive ./...`).
  - Requests use HTTP/1.1, the only protocol IEPNB serves. TLS verification is never disabled, redirects enforce strict same-origin + canonical unescaped path + exact WFS KVP query parity, `403`/`429`/`500`/`502`/`504` and permanent TLS/compression errors perform zero retries, and `503` permits at most one bounded retry when `Retry-After` is absent or a single unambiguous value `<= 5s` (a present blank, conflicting, unparseable, or `> 5s` `Retry-After` fails closed with zero retries).

## License

MIT — see [LICENSE](LICENSE). The data is **IEPNB / MITECO**; keep the attribution when you reuse it. This project is not affiliated with MITECO.
