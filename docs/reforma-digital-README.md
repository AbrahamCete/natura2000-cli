# natura2000-cli

[natura2000-cli](https://github.com/AbrahamCete/natura2000-cli), de AbrahamCete (MIT): consulta la
Red Natura 2000 (1.862 espacios LIC, ZEC y ZEPA) y los Espacios Naturales Protegidos de España
(1.934 ENP, incluidos los Parques Nacionales) a través del servicio público OGC GeoServer WFS 2.0.0
del MITECO / Banco de Datos de la Naturaleza (`iepnb.gob.es`, **CC-BY 4.0**). Emite JSON por
defecto en órdenes de datos y versión (texto plano en ayuda), ofrece `--human` saneado contra
secuencias de terminal y BiDi, y usa códigos de salida estables (`0` éxito, `1` red/upstream/403/429,
`2` validación o configuración, `3` código no encontrado en `site`). Incluye `check`, `rn2000`,
`enp`, `site`, `layers` y servidor `mcp`. Genera binarios Go autónomos (`CGO_ENABLED=0`) sin
dependencias externas para Linux, macOS y Windows; para usarlo en local, sigue su README.

No requiere cuenta ni clave de API ni guarda sesiones, cookies o ficheros locales. Solo realiza
peticiones HTTP `GET` de lectura: ninguna orden modifica datos. No instala servicios ni abre
navegadores, exige mismo origen, ruta canónica y parámetros WFS intactos en redirecciones, y nunca
desactiva la verificación TLS (`InsecureSkipVerify`) ni intenta eludir controles anti-bot.

`natura2000 mcp` expone un servidor MCP por stdio con cinco herramientas de solo lectura
(`readOnlyHint: true`, `destructiveHint: false`, `idempotentHint: true`, `openWorldHint: true`):
`natura2000_check_point`, `natura2000_search_rn2000`, `natura2000_search_enp`,
`natura2000_get_site` y `natura2000_list_layers`. Un agente lo arranca en local con
`{"command": "natura2000", "args": ["mcp"]}`.

## Límites y fuente de datos

- Usa únicamente los endpoints WFS 2.0.0 verificados del MITECO IEPNB en `https://iepnb.gob.es`:
  `/geoserver/RN2000/wfs` (`RN2000:rn2000_2024`, 1.862 espacios) y `/geoserver/ENP/wfs`
  (`ENP:enp_2024`, 1.934 espacios). Solicita atributos `propertyName` sin geometrías y excluye los
  campos de serialización Java (`list_ids_ccaa`, `list_normas`) para evitar descargas pesadas y
  artefactos `[Ljava.lang...`. No consulta `pro.iepnb.gob.es` ni `geoserver.iepnb.es`. Respeta
  `HTTP_PROXY`/`HTTPS_PROXY` hacia `iepnb.gob.es`; `NATURA2000_BASE_URL` se limita a `localhost`
  ASCII o IPs loopback sin proxy, marca `local_test_override` y falla en cerrado si está vacío.
- **Cribado informativo, no certificado legal**: `check` lanza consultas WFS `bbox` (`CRS:84`)
  concurrentes con `tolerance_m` (1–5000 m, por defecto 10 m) que evalúan solapamiento por
  envolvente espacial y pueden devolver coincidencias fuera del límite exacto de un multipolígono
  irregular. `has_protected_matches` e `in_protected_bbox_matches` son triestado (`true`, `false` o
  `null` si hay truncado o falta `numberMatched`, sin usar `totalFeatures` como respaldo). Verifique
  límites legales en el visor oficial del IEPNB o ante la autoridad ambiental competente.
- Valida límites exactos de España (`lat [26, 45]`, `lon [-20, 6]`) con aritmética decimal exacta
  antes de red, rechaza comodines e inyección CQL, banderas repetidas y filtros vacíos, acota las
  respuestas a 16 MiB, redacta URLs en `ExceptionReport` y reintenta a lo sumo una vez solo en
  `503` (con `Retry-After` único <= 5 s; cabeceras en blanco o en conflicto fallan en cerrado) o
  error transitorio de red.

## Solapes

No existe otro CLI ni MCP para Red Natura 2000 y Espacios Naturales Protegidos del IEPNB en
`packages/` ni en `clis/`.

## Al mover `upstream/`

`upstream/` fija el último commit revisado de natura2000-cli. En cada bump, verifica que
`listTools()`, `handleToolCall()` (`internal/mcp/server.go`) e `internal/iepnb/client.go` son de
solo lectura y que `go.mod` sigue sin dependencias externas.
