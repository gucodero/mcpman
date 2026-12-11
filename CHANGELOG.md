# Registro de cambios

Lo que cambia en mcpman para quien lo usa, por versión. El formato es el de
[Keep a Changelog](https://keepachangelog.com/es-ES/1.1.0/), y las versiones
siguen el [versionado semántico](https://semver.org/lang/es/). Mientras la
versión sea 0.x, una versión menor puede traer cambios incompatibles, que aquí
van marcados con **Incompatible**.

## [Sin publicar]

## [0.1.0] - 2026-12-10

### Agregado

- `mcpman init` prepara el módulo y el manifiesto del proxy.
- `mcpman generate` fija los catálogos obtenidos con `netman mcp inspect` en un
  lock con SHA-256. `mcpman build` genera las salidas, verifica sus hashes y
  compila el proxy.
- Proxy MCP Streamable HTTP con un prefijo por proyecto en herramientas,
  prompts y recursos.
- Validación OAuth por JWKS o introspección y reenvío del token del usuario
  solo a los destinos del manifiesto dentro del mismo recurso OAuth.
- Sesiones, listados paginados, avisos `listChanged` y cancelación de solicitudes.
- Requiere Go 1.26 y netman v0.13.1 o posterior con soporte para el catálogo v1.

[0.1.0]: https://github.com/gucodero/mcpman/releases/tag/v0.1.0
