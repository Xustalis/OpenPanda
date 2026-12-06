# Seguridad

Idiomas: 简体中文（为准）[SECURITY.md](SECURITY.md) · [English](SECURITY.en.md) · [日本語](SECURITY.ja.md) · Español · [Deutsch](SECURITY.de.md)

*Traducción al español de [SECURITY.md](SECURITY.md); en caso de discrepancia rige la versión en chino.*

OpenPanda es un núcleo de orquestación de tareas P2P que se ejecuta en
sus propios dispositivos. Este documento explica su modelo de confianza,
las líneas rojas del despliegue y el canal para notificar
vulnerabilidades. **Léalo antes de conectar cualquier nodo a una red.**

## Modelo de confianza

- **Un único secreto compartido protege toda la red (P2-8, parcialmente
  mitigado).** La única credencial de pertenencia en el bus entre nodos
  es `shared_secret` (`OPENPANDA_SHARED_SECRET`). La firma de identidad
  de `hello` es `HMAC-SHA256(secret, nodeID + ":" + ts + ":" + nonce)`,
  que vincula una marca temporal y un nonce por marcación para limitar
  la reutilización (véase [`docs/protocol.md`](docs/protocol.md)).
  Además, cada nodo mantiene una clave de identidad Ed25519 persistente:
  el consentimiento de tier-2 (irreversible) viaja con la tarea como una
  firma `Ed25519(taskID, authorized, ts, ConsentDigest)`, y el lado
  ejecutor la verifica contra la clave pública del nodo de origen
  registrada en su directorio (`internal/core/nodekey.go`); las firmas
  extraídas o manipuladas se rechazan directamente. `panda nodes verify`
  fija manualmente las huellas de los nodos, y un hello con clave nueva
  de un nodo fijado se rechaza. **Verificación del consentimiento:** las firmas
  incompletas, las claves de origen desconocidas y los errores de consulta de claves
  descartan el consentimiento remoto. Las tareas aún pueden recibirse; las
  operaciones de alto riesgo siguen la política de aprobación local del ejecutor.
  Tampoco se hereda el consentimiento sin firma de nodos antiguos. En varios saltos,
  el ejecutor debe registrar primero la clave pública del origen para verificar y
  heredar su consentimiento. **Límite restante:** las identidades sin fijar siguen
  usando confianza en el primer uso (TOFU), y la credencial de pertenencia continúa
  compartida en toda la red. Reserve el nivel predeterminado `mesh` para dispositivos
  plenamente confiables y verifique manualmente las huellas de los nodos.
- **Sandbox de tareas del SO.** `sandbox.mode: off` filtra el entorno y fija
  el directorio de trabajo sin aislamiento del SO. `standard` y `strict`
  requieren un backend disponible (seatbelt en macOS, bubblewrap en Linux,
  AppContainer nativo en Windows 10+). Si falta o no se puede establecer la
  política de forma segura, se rechaza el inicio sin degradación automática.
  Cada ejecución en Windows usa un token `WRITE_RESTRICTED` y un SID nuevos:
  solo puede escribir en el directorio de la tarea y en rutas autorizadas
  explícitamente, aunque otras rutas tengan ACL públicas de escritura para
  AppContainer. `strict` también elimina el permiso de lectura de este paquete
  y protege la herencia DACL en las raíces de lectura denegada. Los permisos de
  lectura públicos de AppContainer/capability, las ACL no admitidas o los reparse
  points anidados hacen que se rechace la política, sin revocar permisos
  compartidos de otras aplicaciones. Las limitaciones de permisos temporales,
  herramientas, hardlinks, loopback, rutas fijadas y recuperación se describen en
  [Sandbox de Windows](docs/windows-sandbox.en.md) (en inglés). Solo seleccionar
  explícitamente `off` permite ejecutar sin aislamiento del SO.
  No todos los entornos de ejecución de Windows son compatibles: en las pruebas se rechazó el acceso de Python 3.14 al dispositivo criptográfico del sistema. Los fallos de inicialización de DLL muestran un diagnóstico sin relajar el aislamiento ni repetir la ejecución sin protección.
- **Límite del cifrado de transporte.** Desde v0.0.11, cuando ambos pares
  anuncian la capacidad `sessaead` en `hello` y existe un secreto
  compartido, la conexión activa un AES-256-GCM por conexión justo tras
  el saludo — la clave se deriva por HKDF del secreto compartido y de
  ambos nonces de hello, vinculada a ambas identidades y fresca por
  marcación; desde entonces todo marco de aplicación viaja sellado, de
  modo que un observador en el camino no puede leer el plano de tareas ni
  inyectar marcos. Solo los enlaces que no negocian cifrado de sesión
  se enfrentan a la puerta de texto plano (evaluada tras el saludo,
  `cleartextOK`): las marcaciones `ws://` solo se permiten a loopback /
  Tailscale (100.64.0.0/10, `fd7a:115e:a214::/48`, `*.ts.net`) o a
  rangos/hosts listados en `network.allow_cleartext_for` — todo otro
  destino debe ser `wss://` (TLS terminado en un proxy inverso), pares
  `punch:` (el plano UDP) o estar explícitamente cubierto por
  `network.allow_cleartext`; el texto plano entrante se juzga por la IP
  de origen de la misma forma. El plano de datagramas UDP se envuelve de
  extremo a extremo en AES-256-GCM (claves separadas por dominio del
  secreto compartido); las cargas útiles DTN bundle v2+ también se
  cifran y firman con AES-256-GCM, y los bundles manipulados nunca se
  entregan. **Los enlaces en texto plano solo se permiten en rutas ya
  cifradas por debajo (loopback / WireGuard / Tailscale / proxy TLS), o
  en rutas que activaron `sessaead` por sí mismas tras el saludo.**
- **La cadena de auditoría está firmada, pero anclada dentro de la base
  de datos.** `task_events` y `audit_log` llevan firmas Ed25519 por fila
  sobre la cadena de hash (P2-9); la verificación se vincula a la clave
  pública del nodo local (volver a firmar tras cambiar la clave se
  rechaza), y una cadena firmada no puede retroceder a filas sin firmar
  (anti-truncamiento). Pero el ancla de la firma vive en la propia base
  de datos: **un prefijo de historial sin firmar no puede distinguirse
  de uno reescrito por completo**. Endurecer esto requiere atestación
  externa (exportar/notarizar la cabeza de la cadena) y sigue en la
  hoja de ruta.
- **La autoactualización verifica una firma Ed25519 separada.** Desde
  v0.0.11-preview el canal oficial publica `checksums.txt.sig` — una
  firma separada sobre `checksums.txt`. La clave pública oficial de
  releases está compilada en cada binario (valor por defecto en
  `internal/version.ReleasePubKey`; el empaquetado puede rotarla por
  ldflags), así que las sumas falsificadas que viajan por el mismo canal
  que el archivo se rechazan directamente:

  `a84a556bd45ee7743437d7b9b0c4f6e0df34c496f639b5a045d5de484f128560`

  Las compilaciones antiguas sin clave integrada (artefactos compilados
  antes de v0.0.11-preview) rechazan las actualizaciones por defecto:
  establezca `OPENPANDA_UPDATE_PUBKEY=<la clave anterior>` para una
  actualización verificada al canal firmado, o explícitamente
  `OPENPANDA_UPDATE_UNSIGNED=1` para volver una vez a solo sumas de
  comprobación (los hashes y los archivos cruzan el mismo canal — una
  escotilla de escape, no una postura). `OPENPANDA_UPDATE_REPO` apunta
  las actualizaciones a un canal autoalojado; combínelo con
  `OPENPANDA_UPDATE_PUBKEY` con la clave propia de ese canal.
- **Las instalaciones de skills por URL tienen egress acotado.** `panda
  skill install <url>` y las rutas correspondientes del panel / MCP solo
  permiten https (excepto loopback), y rechazan loopback / direcciones
  privadas / link-local y otras reservadas al momento de marcar,
  evitando que un nodo se convierta en trampolín de sondeo de la
  intranet. Un hub privado configurado mediante `skills.hub_url` está
  exento — esa es la decisión de despliegue del propio administrador.

Consecuencia: **confianza plena e igual por defecto — cada nodo cuenta
como tier `mesh`, y un nodo comprometido compromete toda la malla.** No
extienda la malla a máquinas que no controle por completo. Desde v0.0.11
puede fijar un nivel de confianza por par sobre la identidad del par
(`network.peers[].trust` / `panda nodes trust`, experimental): `guarded`
acota lo que los delegados hacia ese par pueden llevar y admite el trabajo
que origina bajo `network.trust.accept.guarded`, mientras los pares `open`
solo figuran en el directorio y no intercambian delegaciones en modo push.
Un nivel de confianza es una declaración local y unilateral — estrecha su
exposición hacia un par, pero no cambia el hecho subyacente de que poseer
el secreto compartido significa pertenencia.
Las tareas de captura de pantalla y sus artefactos de salida llevan un
estándar aún más estricto: el contenido de pantalla solo circula por
enlaces mesh (`send.guarded.screen` es la excepción explícita del mismo
propietario) — el ejecutor sella `screen_output` al reclamar cuando
resuelve un actuador `screen_sensing`, la marca viaja en `task_result` de
modo que cada salto delegador vuelve a sellar su propia fila, y el lado
que sirve artefactos libera esa salida solo a pares mesh, pese a la
participación y a los grants firmados; una degradación de confianza corta
una transferencia en curso de inmediato en lugar de aguardar el TTL de la
caché de autorización.

Los hooks de ciclo de vida son una extensión local opcional: desactivados por defecto; el hijo hereda un entorno permitido sin credenciales de modelo ni tokens de pares; el comando se evalúa primero y uno de nivel 2 se rechaza salvo que `hooks.allow_tier2` esté activo; cada ejecución escribe una fila de auditoría. Los valores de la tarea llegan al comando solo por variables `PANDA_HOOK_*` — los marcadores como `{title}` se expanden a referencias de variable, no a texto literal — y en Windows se pasan mediante la expansión diferida de `cmd /V:ON`, de modo que un valor nunca entra en el analizador de comandos.

## Verificación de integridad

`panda audit verify` (o el `GET /api/audit` del panel) verifica la cadena
de hash y las firmas Ed25519 de la cadena de auditoría global; `panda
audit verify --task <id>` verifica la cadena de eventos de una sola
tarea. Ambas se vinculan a la clave pública del nodo local, y las firmas
ausentes (dentro de una cadena firmada), las firmas extraídas o volver a
firmar con una clave nueva se reportan como errores.

## Líneas rojas del despliegue

Hasta que llegue la distribución de claves por nodo / la admisión
verificable (un cambio del modelo de confianza, no un parche), lo
siguiente es obligatorio:

1. **Interconectar solo por overlays cifrados.** Conecte los nodos vía
   Tailscale / WireGuard o similar; vincule `listen_addr` a la interfaz
   del overlay; **nunca exponga el puerto del bus en internet público ni
   en una LAN no confiable**. El cifrado de sesión `sessaead` da a los
   enlaces de una LAN confiable un suelo de confidencialidad, pero solo
   autentica el secreto compartido — no detiene ataques activos de quien
   posee el secreto, por lo que la superficie de exposición se mantiene
   mínima en cualquier caso. Si un enlace debe cruzar internet público,
   termine TLS en un proxy inverso y escriba el par como
   `wss://host:port`.
2. **Secretos solo por variables de entorno.** Proporcione
   `shared_secret` únicamente mediante `OPENPANDA_SHARED_SECRET`; nunca
   lo escriba en `config.yaml` ni lo confirme en ningún repositorio.
   Ejemplo de generación: `openssl rand -hex 32`.
3. **Sin capacidades tier-2 para remotos desconocidos.** Otorgue
   capacidades irreversibles (tier-2) en `capabilities.yaml` solo a
   nodos en los que confíe plenamente.
4. **Mantenga el panel en loopback.** Vincule consola / panel
   (`panel_addr`) solo a `127.0.0.1`; en un enlace no loopback sin
   `panel_token` se genera un token temporal único con una advertencia
   llamativa — `/api/*` nunca corre desprotegido, pero un token sobre
   HTTP en texto plano puede interceptarse en el enlace, así que para
   exposición externa prolongada configure un token estable o un proxy
   inverso TLS. No pegue URLs de auto-login que contengan el token en
   chats ni en sistemas de tickets.
5. **Una instalación nueva es alcanzable desde su LAN; la frontera es el
   secreto, no el puerto.** `network.exposure_mode` vale `lan` por defecto: el
   bus se vincula a `0.0.0.0:7836`, el plano UDP lo sigue en todas las
   interfaces y el descubrimiento LAN escucha en `:7837` —los dispositivos de
   la misma red pueden descubrir y emparejar el nodo sin configurar nada—,
   mientras la consola se queda en `127.0.0.1`. El daemon genera un
   `shared_secret` y lo guarda en `config.yaml` en el primer arranque, así que
   el listener siempre se inicia: un secreto vacío no mantiene el nodo en
   local. Un dispositivo desconocido puede abrir el puerto, detectar el nodo y
   leer sus balizas de descubrimiento (id, dirección, versión y clave pública;
   nunca una credencial), pero no pasa la verificación HMAC de pertenencia ni
   puede enviar tareas. Poseer ese secreto equivale a ser miembro, y el nivel
   de confianza por defecto es `mesh` (acepta delegaciones automáticamente, es
   decir, ejecución remota). Para dejar el nodo solo en su máquina, use
   `loopback`: bus, consola y plano UDP vuelven a `127.0.0.1` y el
   descubrimiento queda apagado. Las configuraciones existentes no se
   reescriben: el `loopback` que `panda init` escribió en 0.1.5–0.1.7 se
   mantiene, y una configuración anterior a 0.1.5 que declaraba sus propios
   enlaces se trata como `legacy` y los conserva.

## Despliegue en un host con IP pública

`network.exposure_mode` es el único interruptor de quién puede alcanzar esta
máquina: `loopback` (todo en loopback, descubrimiento apagado), `lan` (por
defecto en instalaciones nuevas: bus alcanzable en la red privada,
descubrimiento encendido, consola en loopback), `public` (alcanzable desde
una interfaz pública; exige `shared_secret` y `panel_token` estables, desactiva
el descubrimiento y rechaza los enlaces en claro) y `legacy` (conserva los
enlaces anteriores a 0.1.5 tal como están escritos). Al cargar se reescriben
`listen_addr` / `panel_addr` / `udp_listen` / `discovery_*`, de modo que
`panda doctor` informa las direcciones realmente vinculadas.

`panel_addr` es `127.0.0.1:7840` por defecto, así que la consola no sale al
exterior. `--lan` y `panda service install --lan` también la vinculan a
`0.0.0.0`, donde HTTP en texto plano solo se protege con un Bearer token
interceptable en la ruta: no lo use directamente en Internet.

Orden de endurecimiento:

1. **Ajuste `exposure_mode` y luego estreche el enlace.** En un host en la
   nube use `public` (o `lan` más una dirección de overlay); apunte
   `network.listen_addr` a la interfaz del overlay (Tailscale / WireGuard);
   ponga `udp_listen` y `discovery_addr` en `off` y `discovery_auto_dial` en
   `false`. Verifique con `ss -lntup | grep panda`.
2. **El grupo de seguridad solo admite el overlay.** Nunca exponga 7836 /
   7837 / 7840 ni los puertos dinámicos de preview a `0.0.0.0/0`.
3. **La consola detrás de un proxy TLS.** Mantenga `panel_addr` en
   `127.0.0.1`, termine TLS en nginx / Caddy y escriba los pares que cruzan
   Internet como `wss://host:port`, nunca `ws://`.
4. **Credenciales y admisión.** Inyecte `shared_secret` solo por
   `OPENPANDA_SHARED_SECRET`, fije un `panel_token` estable por entorno y
   confirme a mano el código corto en `panda pair` — no lo omita con `--yes`.
5. **Apriete el nivel de confianza.** Configure `guarded` / `open` para los
   pares que llegan por Internet; el `mesh` por defecto acepta delegaciones
   automáticamente. El nivel solo endurece la política, no sustituye al
   secreto.

La lista completa está en `SECURITY.en.md` ("Public-host deployment") y
`docs/install.en.md`.

## Notificar vulnerabilidades

No abra issues públicos por fallos en la autenticación de transporte, el
modelo de niveles de permiso o la capa de ocultación de secretos.
Notifíquelos **en privado** al mantenedor (véase el contacto de seguridad
en la configuración del repositorio), con pasos de reproducción. Véase
«Reporting security issues» en [CONTRIBUTING.md](CONTRIBUTING.md).
