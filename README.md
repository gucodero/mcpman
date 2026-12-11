# mcpman

Fija los catálogos MCP de varios proyectos [netman](https://github.com/gucodero/netman)
y los reúne en un servidor MCP Streamable HTTP.

Consulta el [registro de cambios](CHANGELOG.md).

## Uso

Requiere Go 1.26 y netman v0.13.1 o posterior con soporte para el catálogo v1
mediante `netman mcp inspect`. La publicación de salidas usa bloqueo de
directorio en macOS, Linux y BSD.

```sh
go install github.com/gucodero/mcpman/cmd/mcpman@latest
```

En el directorio del proxy, inicializa el módulo y ajusta el manifiesto de
ejemplo para apuntar a tus proyectos.

```sh
mcpman init example.com/mi-proxy
```

El archivo `catalogos_embed.go` se crea en la raíz del módulo para
embeber el lock, los catálogos y las tablas del proxy. La directiva
`//go:embed` solo alcanza archivos de su directorio o de sus subdirectorios.
`init` falla si `catalogos_embed.go` ya existe.

Si instalaste `mcpman` con `@latest` o con una versión publicada, `init` fija en el `go.mod`
del proxy la misma versión de `mcpman` que quedó instalada.

Si instalaste `mcpman` desde un checkout local con `go install ./cmd/mcpman`,
`init` usa `v0.0.0` como versión de desarrollo. En el módulo del proxy, apunta
esa dependencia a tu checkout con
`go mod edit -replace=github.com/gucodero/mcpman=/ruta/a/mcpman`.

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

## Ejecutar con OAuth

El programa que deja `mcpman init` lee la configuración al arrancar. Por
ejemplo, para un emisor que publica JWKS y emite JWT de acceso con
`typ=at+jwt` y un `kid`:

```sh
MCPMAN_OAUTH_RESOURCE=https://mcp.example.com/mcp \
MCPMAN_OAUTH_ISSUER=https://login.example.com \
MCPMAN_OAUTH_JWKS_URL=https://login.example.com/jwks \
MCPMAN_OAUTH_ALGORITHMS=RS256 \
MCPMAN_OAUTH_SCOPES='tools' \
./mcp -listen 127.0.0.1:8080
```

El recurso determina la ruta del montaje y debe ser la única audiencia
del token. Los scopes y algoritmos se separan por espacios. Los algoritmos
admitidos son RS256, RS384 y RS512. Define
`MCPMAN_OAUTH_REQUIRE_TENANT=true` para exigir el claim `tenant` además de
`sub`. Se consultan las claves del emisor en cada petición. Para comprobar
la revocación individual de tokens, configura en su lugar
`MCPMAN_OAUTH_INTROSPECTION_URL`, `MCPMAN_OAUTH_CLIENT_ID` y
`MCPMAN_OAUTH_CLIENT_SECRET`. El endpoint HTTPS debe autenticar al proxy
mediante Basic y confirmar que se trata de un token de acceso Bearer
activo, con `iss`, `aud`, `sub` y `exp`, más `scope` y `tenant` cuando
se exijan.

Cada petición, incluidos los listados, vuelve a verificar el token. Con
JWKS, un token revocado individualmente sigue siendo válido hasta que
expira. Usa tokens de corta duración. Con introspección, el proxy corta
el acceso en la siguiente petición de un token inactivo.

Termina TLS en un frontal que preserve las rutas del montaje y de los
metadatos, y restringe el listener HTTP al frontal.
Un token nuevo y válido del mismo principal (emisor, actor y tenant)
conserva el ID de sesión del cliente. Cada proyecto renegocia su enlace
upstream en el siguiente salto con el nuevo token. Las peticiones y
streams vencen con el token que los autorizó.

### Desplegar los proyectos netman

Opera el proxy y los proyectos como un único recurso OAuth dentro de la
misma frontera de confianza. Configura el mismo emisor en todos y asigna
`OAuthConfig.Resource` con la URL pública del proxy
(`https://mcp.example.com/mcp`) en el hook `NetmanMCP` de cada `cmd/mcp`.
Usa esa misma URL en `MCPMAN_OAUTH_RESOURCE` y como audiencia de los
tokens que emite el proveedor. Cada proyecto aplica su propia política `Authorize`.

Mantén los backends privados, accesibles desde el proxy mediante controles
de red o mTLS. Declara sus endpoints HTTPS internos en el manifiesto.
Consulta la [condición de despliegue](doc/diseno.md#4-autorización-y-frontera-de-confianza).

## Ejecutar en modo de pruebas

`-pruebas-locales` limita la escucha a una dirección IP de loopback y
permite destinos HTTP de loopback. Puedes activar OAuth con las mismas
variables.

```sh
PEDIDOS_MCP_URL=http://127.0.0.1:8090/mcp ./mcp -pruebas-locales -listen 127.0.0.1:8080
```

Conecta el cliente MCP a `http://127.0.0.1:8080/mcp`. Los listados incluyen
las operaciones del catálogo fijado que cada proyecto publica en ese
momento. Las herramientas y los prompts aparecen como `pedidos__nombre`,
y las URIs de recursos llevan el prefijo del proyecto en el esquema. Si
un proyecto falla al listar, el proxy registra la degradación y devuelve
las entradas de los proyectos que sí respondieron.

Los cuatro listados devuelven hasta 64 entradas por página. Sigue
`nextCursor` con la misma sesión y credencial en el mismo método. El cursor
vence en dos minutos. Si cambia el listado o la disponibilidad de algún
proyecto, vuelve a listar desde el principio.

El GET SSE de la sesión avisa de cambios en los listados que el cliente
ya consultó, incluidos los cambios detectados por caída o recuperación.
Los avisos se agrupan y reflejan la visibilidad de esa credencial. Una
sesión dura como máximo ocho horas y se cierra tras quince minutos sin
peticiones. El proxy cierra sus enlaces upstream al terminar la sesión e
intenta el DELETE upstream solo mientras disponga de una credencial vigente.

## Verificación

`TestNetmanIntegration` cubre la integración con dos proyectos netman v0.13.1.
La batería completa necesita acceso a los módulos Go y puertos de loopback.

```sh
go test -count=1 ./...
```

## Licencia

[MIT](LICENSE).
