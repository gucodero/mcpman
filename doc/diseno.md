# Diseño de mcpman

## 1. Resumen y decisiones aprobadas

`mcpman` es un CLI y runtime Go de `github.com/gucodero/mcpman`, público y
MIT. Un proyecto netman sigue produciendo `cmd/server` y `cmd/mcp`.
El segundo despacha por el router en memoria y ejecuta sus structs
`*MCP`, incluso con la API apagada. mcpman compone varios de esos MCP en
un único montaje Streamable HTTP. Extrae sus contratos al construir y
llama por MCP a los `cmd/mcp` desplegados. Cada proyecto conserva la
autorización del usuario real.

Referencia del contrato de origen: [MCP propio, §12](https://github.com/gucodero/netman/blob/v0.13.0/doc/diseno-mcp.md#12-mcp-propio-por-api),
[CLI](https://github.com/gucodero/netman/blob/v0.13.0/cmd/netman/mcp.go),
[inspección](https://github.com/gucodero/netman/blob/v0.13.0/internal/mcpbin/own.go) y
[catálogo](https://github.com/gucodero/netman/blob/v0.13.0/gen/mcp_own.go).

## 2. Manifiesto y comandos

```yaml
version: 1
projects:
  - prefix: pedidos
    path: ../pedidos
    package: ./cmd/mcp
    url: ${PEDIDOS_MCP_URL}
  - prefix: inventario
    module: example.com/inventario@v1.2.0
    package: ./cmd/mcp
    url: https://inventario.interno.example/mcp
```

`mcpman.yaml` admite `path`, `module` o ambos. La ruta es relativa al
manifiesto y apunta a la raíz con `go.mod`. El módulo remoto exige una
versión exacta (también admite pseudoversiones). Con ambos campos,
`path` es la copia de trabajo y su módulo debe coincidir. La versión
remota sirve como referencia para compilar desde una descarga explícita,
sin asumir que la copia local equivale a esa versión. `package` selecciona
un directorio dentro del módulo, por defecto `./cmd/mcp`. `url` indica el
endpoint MCP completo, literal o una referencia a una sola variable de
entorno. Se resuelve al arrancar, admite HTTPS y se valida antes de abrir
el listener. HTTP queda limitado a loopback en modo de pruebas explícito.

Rechazar versiones, campos y claves duplicadas o desconocidas del
manifiesto, proyectos vacíos, prefijos repetidos o fuera de
`[a-z][a-z0-9-]{0,31}`, paquetes que escapen de la raíz y URLs con
credenciales, query o fragmento. Detectar colisiones tras prefijar y
validar el nombre final contra el protocolo negociado. El diagnóstico
indica código, proyecto y campo u operación. El CLI devuelve 0 en éxito,
2 en uso o manifiesto inválido y 1 en los demás fallos.

| Código | Motivo |
|---|---|
| MP001 | Manifiesto, destino o configuración OAuth inválidos, o variable sin resolver al arrancar |
| MP002 | Fuente, paquete o versión efectiva de netman no resoluble |
| MP003 | Fallo de inspección, con diagnóstico netman preservado y saneado |
| MP004 | Catálogo incompatible, operación inválida o colisión |
| MP005 | Salida faltante, modificada o incoherente con el catálogo fijado |

### Extracción y salidas

- `mcpman init` prepara el manifiesto, `go.mod` y `cmd/mcp/main.go` con
  entrada al runtime y directiva de generación. Crea `catalogos_embed.go`
  en la raíz del módulo para embeber el lock, los catálogos y las tablas.
  La directiva `//go:embed` solo alcanza archivos de su directorio o de
  sus subdirectorios. `init` falla ante destinos ocupados, incluido
  `catalogos_embed.go`. La configuración OAuth se inyecta al arrancar.
- `mcpman generate` lee el manifiesto e invoca, desde cada raíz,
  `go run -mod=readonly github.com/gucodero/netman/cmd/netman mcp inspect ./cmd/mcp`
  con el paquete seleccionado. Resuelve y registra la versión efectiva
  desde el módulo del proyecto, incluido un `replace` si existe. Para
  fuentes publicadas descarga el módulo fijado con Go, registra sus sumas
  y analiza una copia aislada. Un reemplazo local requiere una fuente
  local explícita y se registra como tal. Usa `GOWORK=off`, tags y
  toolchain definidos para el build. Ejecuta el CLI como subproceso con
  plazo y entorno acotado, sin secretos de ejecución ni hooks de la app.
- Guarda los JSON originales en `catalogos/<prefijo>.json` y
  `mcpman.lock.json` con versión de lock, origen efectivo, paquete,
  versión de netman y reemplazo, tags, toolchain, versión de catálogo y
  SHA-256 de cada JSON y de `cmd/mcp/catalogo_gen.go` (`generatedSHA256`).
  Ese archivo contiene las tablas necesarias para enrutar. Orden estable,
  sin fechas ni rutas absolutas en las salidas. Valida todas las entradas
  antes de publicar salidas, protege archivos ajenos y serializa
  escritores. Publica el lock al
  final. `mcpman build` verifica los hashes de los JSON y de las tablas
  antes de compilar, de modo que una interrupción deje una discrepancia
  detectable. El binario vuelve a verificarlos al arrancar.
- `mcpman generate -check` repite la extracción y compara el lock y las
  salidas, incluidos faltantes y obsoletos, sin escribir en los proyectos
  ni en el módulo del proxy. `mcpman build` genera y compila el binario
  con `go build`. Ambos aceptan `-modulos` para elegir la fuente remota
  cuando hay dos orígenes. La extracción puede requerir caché o red de
  Go. Con las salidas fijadas, `go build ./cmd/mcp` solo requiere las
  dependencias del proxy. Ningún paso de extracción consulta los MCP
  desplegados.

## 3. Runtime y catálogo

| Alternativa | Alcance |
|---|---|
| Generar sobre `netman/mcp` | Reusa límites, registro y OAuth y hereda el modelo de composición de router y rutas fijadas. B y C llaman a APIs HTTP con sus contratos y política. Sus compositores no ofrecen un cliente MCP por usuario ni agregación de sesiones. |
| Runtime mcpman sobre el SDK Go de MCP | Implementa ambos lados de Streamable HTTP, permite controlar el catálogo visible por usuario y traduce identidades de protocolo. mcpman mantiene el código de composición y las pruebas de OAuth. |

Generar un programa Go pequeño sobre un runtime propio con
`github.com/modelcontextprotocol/go-sdk`, fijado en `go.mod`. Usar sus
transportes, tipos y middleware de autorización, tomando como referencia
el montaje de [OAuth de netman](https://github.com/gucodero/netman/blob/v0.13.0/mcp/oauth.go).

Leer el sobre v1 (`version`, `module`, `package`, `mount`,
`operations`) y comprobar su procedencia. Indexar por clase e ID
estático y guardar el `name` o `uri` que usa el protocolo. Esquemas,
argumentos, MIME y anotaciones describen el contrato declarado. Los
bindings HTTP son informativos. Conservar campos aditivos desconocidos
en el JSON fijado, rechazar clases desconocidas y exigir un lector
explícito para v2 antes de regenerar. Las versiones del lock, del
catálogo y del protocolo evolucionan por separado.

### Nombres y URIs

Tools y prompts se publican como `<prefijo>__<nombre>`. El separador
queda fuera del alfabeto del prefijo. Se resuelve por clase y tabla, y
se envía al proyecto el nombre original con sus argumentos intactos.

Para URIs jerárquicas, anteponer `mcpman+<prefijo>+` al esquema.
`pedidos://ventas/facturas/{id}?vista=corta` se publica como
`mcpman+pedidos+pedidos://ventas/facturas/{id}?vista=corta`. Se retira
solo esa envoltura al leer. El esquema resultante sigue siendo válido y
el prefijo es inequívoco aunque el esquema original contenga `+`.
Conservar autoridad, segmentos, escapes, variables y query. Usar la
forma de origen para validar y resolver, con pruebas de paridad con
netman para el host en minúsculas, escape canónico por segmento y
rechazo de coincidencias ambiguas. Evitar envolver la URI como un
segmento escapado, porque ocultaría las variables de la plantilla.
Reescribir también las URIs propias que vuelvan en contenidos y enlaces
MCP tipados del mismo proyecto. Las URLs externas y el texto libre
conservan su significado. La versión inicial admite la gramática
jerárquica de netman para recursos y plantillas.
[Gramática de netman](https://github.com/gucodero/netman/blob/v0.13.0/internal/mcpuri/uri.go).

### Descubrimiento y llamadas

- El catálogo fijado acota las operaciones publicables. Consultar a cada
  proyecto con el token del actor y fusionar la intersección de sus
  listados vivos con el catálogo, en orden estable por nombre o URI.
  Conservar los metadatos MCP vivos para las entradas coincidentes.
  Una operación añadida o renombrada por un hook queda fuera hasta que
  tenga un descriptor estático. Un proyecto inaccesible se omite del
  listado y se registra como degradado. Las llamadas pasan siempre por
  la autorización actual del proyecto, incluso si el cliente conoce el
  nombre sin haberlo listado.
- Consumir todas las páginas de cada upstream con límites de tiempo,
  páginas y elementos, y detectar cursores repetidos. Si un proyecto
  falla a mitad, descartar su listado parcial. El cursor del proxy es
  opaco y acotado en el tiempo, ligado a sesión, credencial, método,
  posición y huella del listado. Revalidar el listado al continuar y
  pedir que se reinicie si cambia la visibilidad o disponibilidad. Los
  cursores ajenos o caducos reciben un error de parámetros.
  El proxy emite páginas de 64 entradas y cifra y autentica los cursores
  con una clave efímera. Cada cursor dura dos minutos.
- Resolver `tools/call`, `prompts/get` y `resources/read` por prefijo y
  contrato. En lecturas usar primero la resolución exacta o por plantilla
  sin ambigüedad. Preservar argumentos, contenidos, MIME, datos
  estructurados y `isError`. Una operación desconocida o fuera del
  contrato se rechaza antes de abrir una sesión. Una caída, saturación o
  timeout produce un error MCP saneado que identifica el proyecto para la
  operación solicitada. Una denegación del proyecto conserva su carácter
  de denegación. Nunca reintentar automáticamente una llamada que pudo
  haberse ejecutado, aunque se pierda la respuesta.

### Sesiones y operación

Mantener una sesión upstream perezosa por sesión del cliente, proyecto
y credencial validada. En cada salto negociar `initialize` y
capacidades, enviar `initialized`, y usar el ID de sesión y la versión
negociada de ese salto. Aislar IDs, streams y cursores entre actores y
tenants. Renovar las sesiones de salida si cambia la credencial. La
sesión del cliente se liga al principal (emisor, actor, tenant) y
conserva su ID al renovar el token. La huella del token distingue los
enlaces upstream. Cerrar los enlaces al terminar la sesión del cliente
o al apagar el proxy. Un 404 de sesión invalida ese enlace y permite
reiniciar en la siguiente llamada.

Propagar el contexto de cancelación del cliente y, si corresponde, la
notificación MCP con el ID del salto upstream. Acotar concurrencia y
tamaño por proyecto, limitar el fan-out y aplicar plazos por conexión,
listado y llamada dentro del plazo global. Cada petición y stream SSE vence a más
tardar con el token que lo autorizó.
El plazo global es de 15 segundos, con hasta
3 para conectar, 5 para listar un proyecto y 10 para una llamada. Cada
listado upstream admite hasta 64 páginas, 10 000 elementos y 8 MiB de
elementos y cursores. Cada respuesta upstream de operación tiene un tope de 8 MiB. El SDK limita
el tamaño de cada evento en los streams de avisos.
El proxy usa hasta ocho workers por listado, admite ocho operaciones
simultáneas por proyecto y reserva un cupo separado de 32 streams de
avisos por proyecto. La sesión cliente vence a las ocho horas o tras
quince minutos sin peticiones.

Si un upstream anuncia `listChanged`, consumir sus avisos por la sesión,
invalidar el listado afectado y enviar al cliente la notificación MCP
de la clase correspondiente, agrupada y sin datos de otros actores.
El proxy vuelve a consultar los listados ya observados con la credencial
de ese enlace y compara su proyección visible antes de enviar un aviso
por el transporte del SDK de esa misma sesión y credencial. Aplica la misma
comparación al detectar una caída o recuperación. Publica las tres
capacidades `listChanged`.
Suscripciones a recursos, sampling, elicitation y otras llamadas
iniciadas por el servidor quedan fuera de la primera versión.
[Transporte MCP](https://modelcontextprotocol.io/specification/2025-11-25/basic/transports).

## 4. Autorización y frontera de confianza

El binario generado lee OAuth de `MCPMAN_OAUTH_*` al arrancar. Admite
JWKS con algoritmos RSA explícitos o introspección autenticada por
petición. La [configuración](../README.md#ejecutar-con-oauth)
se valida antes de escuchar. En producción se exige OAuth y destinos
HTTPS. El frontal público termina TLS y conserva las rutas.

El proxy publica la URL HTTPS canónica de su montaje como `resource`,
por ejemplo `https://mcp.example.com/mcp`. Sirve Protected Resource
Metadata en `/.well-known/oauth-protected-resource/mcp` con ese
`resource`, `authorization_servers`, scopes de entrada y transporte
Bearer por cabecera. El cliente solicita ese `resource` al emisor.
El desafío `WWW-Authenticate` apunta a los metadatos del proxy. Usar
400 para cabeceras malformadas, 401 para token ausente o inválido y
403 para alcance insuficiente. Incluir el alcance mínimo en el desafío
cuando se conoce. Evitar trasladar desafíos internos al cliente.
[Autorización MCP](https://modelcontextprotocol.io/specification/2025-11-25/basic/authorization).

En cada petición HTTP, antes de resolver o reenviar, validar un único
`Authorization: Bearer`. Comprobar que es un access token activo,
emitido por el emisor configurado, con audiencia exacta del recurso
canónico compartido, identidad y tenant cuando se requiere, expiración
y vigencia temporal, y scopes de entrada. Verificar firma con claves
del emisor y algoritmos permitidos, o introspección autenticada que
confirme esos datos. Fallar cerrado. Verificar la pertenencia de la
sesión al principal (emisor, actor, tenant) antes de consultar proyectos.
Enviar el mismo token solo por `Authorization`
a los MCP internos autorizados para ese recurso, en cada petición
del salto. Cada proyecto repite la verificación y aplica su
`Authorize` actual para descubrir y ejecutar operaciones. El proxy
puede restringir más con su catálogo. No añade scopes ni sustituye
la identidad por una credencial de servicio.

**Condición de despliegue.** Proxy y proyectos se operan como un solo
recurso OAuth, con un único montaje público y backends privados,
administrados dentro de la misma frontera de confianza. El emisor
emite explícitamente para ese recurso y cada `cmd/mcp` usa la URL
pública del proxy en `OAuthConfig.Resource`, aunque su dirección
interna sea otra. Netman exige esa cadena exacta en `Audiences`.
Restringir el acceso a los backends desde el proxy mediante controles
de red o mTLS y configurar destinos por operador, con TLS validado,
lista de destinos permitidos y redirecciones deshabilitadas. La
audiencia compartida aumenta el impacto del robo de un token o del
compromiso de un backend.
[Verificación de audiencia en netman](https://github.com/gucodero/netman/blob/v0.13.0/mcp/oauth.go).

**Límite frente a MCP.** La especificación exige validar el destinatario
y prohíbe expresamente pasar el token recibido a un upstream. Compartir
emisor y audiencia entre servidores MCP independientes no crea una
excepción, ni siquiera con un token de varias audiencias. El diseño
permite el reenvío como transporte *interno* de la credencial dentro
del mismo servidor de recursos lógico. La especificación no concede
una excepción explícita para un salto MCP interno, por lo que el modo
no puede presentarse como un proxy MCP conforme entre servidores
independientes. Si un proyecto tiene su propio recurso público,
audiencia o frontera de confianza, queda fuera de este modo. Para
incorporarlo haría falta otro diseño de delegación con un token
distinto, emitido para ese upstream y restringido al usuario.
[Reglas de audiencia y reenvío](https://modelcontextprotocol.io/specification/2025-11-25/basic/authorization#token-audience-binding-and-validation).

Registrar proyecto, método, duración, ID de correlación y resultado.
Excluir tokens, cabeceras, IDs de sesión, argumentos, respuestas y
URIs que incluyan datos del usuario de logs y trazas. Limitar duración
y retención de sesiones y credenciales. Cada petición, incluidos los
listados, vuelve a verificar el token. Con JWKS, la revocación individual
surte efecto al expirar el token. Se recomiendan tokens de corta duración.
Con introspección, un token inactivo recibe 401 en la siguiente petición.

## 5. Trabajo en netman

- El catálogo v1 alcanza para las cuatro clases declaradas. La
  autorización, las capacidades y los metadatos MCP definitivos vienen
  del servidor vivo. No hace falta exportar guards, hooks, reglas de
  scopes ni bindings adicionales.
- Documentar el despliegue privado con `OAuthConfig.Resource`
  compartido y verificarlo con v0.13.1. Si se necesita fijar
  operaciones dinámicas, añadir una declaración estática inspeccionable
  y pruebas de paridad con lo publicado. Versionar el catálogo si
  cambia su contrato de forma incompatible.

## 6. Plan de implementación

Cada tramo entra como un PR pequeño a `main`.

| Tramo | Aceptación |
|---|---|
| 1. Manifiesto e inspección | Fixtures v1 reproducibles desde origen local y módulo fijado. Rechazar v2, errores de netman y manifiestos inválidos. `-check` detecta deriva sin tocar fuentes ni salidas. |
| 2. Generación y despacho | Compilar un binario desde salidas fijadas. Con dos servidores de prueba, verificar nombres iguales bajo prefijos distintos, tools, prompts, recursos y plantillas con escapes y query, y preservación de resultados MCP. |
| 3. OAuth y sesiones | Verificar PRM y desafío, emisor y audiencia incorrectos, expiración, revocación, falta de scopes y aislamiento de actores y tenants. Comprobar que solo el destino permitido recibe el mismo bearer y que el proyecto aplica su política actual. |
| 4. Operación | Probar paginación en ambos saltos, cursores inválidos, notificaciones filtradas, expiración de sesión, cancelación, límites y caída/recuperación de un proyecto sin impedir el uso del otro. Una llamada interrumpida que pudo escribir no se duplica. |
| 5. Integración real | Usar `go run github.com/gucodero/netman/cmd/netman@v0.13.1 init -dir <dir> <modulo>` dos veces con módulos distintos, fijar netman v0.13.1 en ambos, añadir structs y configurar OAuth y políticas diferentes. Generar y arrancar solo sus `cmd/mcp`. Inspeccionar y construir el proxy, listar por usuario, ejecutar la ruta de saludo y los structs, leer una plantilla expandida y comprobar una llamada denegada. Apagar un upstream y repetir contra el sano. |

El tramo 5 se verificó con `TestNetmanIntegration`, usando dos proyectos netman v0.13.1.
Los cinco tramos del plan de implementación están completos.

## 7. Retiro de B y C en netman

1. Publicar mcpman con la prueba real pasando y documentar la migración.
   Migrar primero B `-remote`, desplegando `cmd/mcp` propio allí donde
   antes se llamaba a la API remota. Inventariar instalaciones que
   necesitan mantener separados el proceso de negocios y el MCP, y
   trasladar las operaciones de `-local` al MCP propio donde aplique.
   Deprecar B, mantener generación y ejecución durante una ventana de
   transición y retirar sus flags y consulta de política cuando dejen
   de tener consumidores.
2. Deprecar C después de migrar B y comprobar los casos del gateway.
   Las herramientas compuestas se trasladan a un MCP propio o esperan
   soporte explícito. Verificar filtros de exposición, nombres
   publicados, auditoría y delegación en cada migración. Mantener C
   mientras haya gateways entre dominios de autorización o dependencias
   de composición sin sustituto. Retirar sus comandos y runtime tras
   la transición. Conservar la infraestructura de política compartida
   hasta que el último consumidor de B o C la deje de usar.

## 8. Preguntas abiertas para Pablo

1. ¿Qué emisor y URL pública canónica usaremos en la primera integración?
2. ¿Qué instalación de B y qué gateway C servirán de pilotos de migración?
