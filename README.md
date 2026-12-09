# mcpman

Fija los catálogos MCP de varios proyectos [netman](https://github.com/gucodero/netman)
y los reúne en un servidor MCP Streamable HTTP.

## Uso

Requiere Go 1.26 y una versión de netman que exponga el catálogo v1 mediante
`netman mcp inspect`, como v0.13.0. Desde este repositorio, instala el comando
con `go install ./cmd/mcpman`. La publicación de salidas usa bloqueo de
directorio en macOS, Linux y BSD.

En el directorio del proxy, inicializa el módulo y ajusta el manifiesto de
ejemplo para apuntar a tus proyectos.

```sh
mcpman init example.com/mi-proxy
```

El archivo `catalogos_embed.go` se crea en la raíz del módulo para
embeber el lock, los catálogos y las tablas del proxy. La directiva
`//go:embed` solo alcanza archivos de su directorio o de sus subdirectorios.
`init` falla si `catalogos_embed.go` ya existe.

Si instalaste `mcpman` desde un checkout local, `init` usa `v0.0.0` como
versión de desarrollo. En el módulo del proxy, apunta esa dependencia a tu
checkout con `go mod edit -replace=github.com/gucodero/mcpman=/ruta/a/mcpman`.

Un manifiesto con dos proyectos puede quedar así.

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
Declara el endpoint MCP completo mediante una URL HTTPS, una URL HTTP con
dirección IP de loopback o una sola referencia a una variable de entorno.
Si la URL incluye un puerto explícito, debe estar entre 1 y 65535. La
generación valida su forma y extrae el catálogo del código Go. El binario
resuelve las variables y valida los destinos antes de abrir el listener.

```sh
mcpman generate
mcpman generate -check
mcpman generate -modulos
mcpman build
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
orígenes y hashes de los JSON y de las tablas en `cmd/mcp/catalogo_gen.go`.
`go generate ./cmd/mcp` ejecuta la misma generación si `mcpman` está en el
`PATH`. Puede regenerar catálogos ausentes y retirar los
obsoletos que coincidan con el hash del lock anterior. Si un catálogo
obsoleto ya falta, continúa la publicación. Para los catálogos vigentes,
acepta también los bytes exactos de la nueva salida, incluso cuando aún
no figuran en el lock. Cualquier otro contenido existente devuelve MP005
antes de escribir las salidas. `-check` repite la inspección y reporta
faltantes y diferencias sin escribir.

`build` genera, verifica los hashes y ejecuta `go build` para producir el
binario `mcp`. También acepta `-modulos`. Con las salidas fijadas y las
dependencias Go preparadas, puedes compilar con `go build ./cmd/mcp` sin
volver a inspeccionar las fuentes. El binario comprueba el lock contra los
catálogos y las tablas embebidas antes de servir.

La inspección usa el toolchain local con `GOWORK=off`. Go puede requerir
caché o acceso a la red. Netman selecciona los tags de su directiva de
generación y el SHA-256 del lock fija el catálogo resultante.

El comando devuelve 0 en éxito, 2 ante un uso o manifiesto inválido y 1
ante fallos de resolución, inspección, catálogo o salidas.

## Ejecutar en modo de pruebas

Hasta que se implemente OAuth, el proxy requiere `-pruebas-locales` y
escucha únicamente en una dirección IP de loopback.

```sh
PEDIDOS_MCP_URL=http://127.0.0.1:8090/mcp ./mcp -pruebas-locales -listen 127.0.0.1:8080
```

Conecta el cliente MCP a `http://127.0.0.1:8080/mcp`. Los listados incluyen
las operaciones del catálogo fijado que cada proyecto publica en ese
momento. Las herramientas y los prompts aparecen como `pedidos__nombre`,
y las URIs de recursos llevan el prefijo del proyecto en el esquema. Si
un proyecto falla al listar, el proxy registra la degradación y devuelve
las entradas de los proyectos que sí respondieron.

## Licencia

[MIT](LICENSE).
