# mcpman

Fija los catálogos MCP de varios proyectos [netman](https://github.com/gucodero/netman)
y verifica que correspondan a sus fuentes.

## Uso

Requiere Go 1.26 y una versión de netman que exponga el catálogo v1 mediante
`netman mcp inspect`, como v0.13.0. Desde este repositorio, instala el comando
con `go install ./cmd/mcpman`. La publicación de salidas usa bloqueo de
directorio en macOS, Linux y BSD.

Crea un `mcpman.yaml` en el directorio donde correrás el comando.

```yaml
version: 1
projects:
  - prefix: pedidos
    path: ../pedidos
    url: ${PEDIDOS_MCP_URL}
  - prefix: inventario
    module: example.com/inventario@v1.2.0
    package: ./cmd/mcp
    url: https://inventario.example.com/mcp
```

Cada proyecto declara una ruta relativa, un módulo con versión exacta o
ambos. Si declara ambos, el `go.mod` local debe tener el mismo módulo y
`-modulos` selecciona la descarga. El paquete por defecto es `./cmd/mcp`.
El endpoint debe ser HTTPS o una sola referencia de entorno. Si la URL
incluye un puerto explícito, debe estar entre 1 y 65535. La generación
valida su forma y extrae el catálogo del código Go.

```sh
mcpman generate
mcpman generate -check
mcpman generate -modulos
```

`generate` y `generate -check` inspeccionan una copia temporal de cada
módulo y la elimina al terminar su inspección. La copia está sujeta al plazo
de inspección y devuelve MP002 si el tamaño total de sus archivos supera
512 MiB. Omite `.git` y los enlaces simbólicos que salen del módulo.
Los reemplazos a directorios se admiten en fuentes locales cuando la ruta
es relativa y apunta dentro del módulo. Los reemplazos a directorios en módulos remotos devuelven MP002, al igual
que las rutas absolutas o externas en módulos locales.

`generate` guarda los bytes originales del catálogo en
`catalogos/<prefijo>.json` y publica `mcpman.lock.json` al final con los
orígenes y hashes. Puede regenerar catálogos ausentes y retirar los
obsoletos que coincidan con el hash del lock anterior. Si un catálogo
obsoleto ya falta, continúa la publicación. Para los catálogos vigentes,
acepta también los bytes exactos de la nueva salida, incluso cuando aún
no figuran en el lock. Cualquier otro contenido existente devuelve MP005
antes de escribir las salidas. `-check` repite la inspección y reporta
faltantes y diferencias sin escribir.

La inspección usa el toolchain local con `GOWORK=off`. Go puede requerir
caché o acceso a la red. Netman selecciona los tags de su directiva de
generación y el SHA-256 del lock fija el catálogo resultante.

El comando devuelve 0 en éxito, 2 ante un uso o manifiesto inválido y 1
ante fallos de resolución, inspección, catálogo o salidas.

## Licencia

[MIT](LICENSE).
