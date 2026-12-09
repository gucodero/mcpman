# mcpman

Junta en un solo servidor MCP los MCP de varios proyectos
[netman](https://github.com/gucodero/netman). Un manifiesto apunta a los
proyectos, `mcpman generate` extrae su catálogo con `netman mcp inspect` y
`mcpman build` construye el proxy, que publica sus operaciones con un prefijo
por proyecto y reenvía cada llamada al `cmd/mcp` desplegado del proyecto dueño.

> **Estado: en diseño.** Todavía no hay código. El diseño está en
> [doc/diseno.md](doc/diseno.md).

## Licencia

[MIT](LICENSE).
