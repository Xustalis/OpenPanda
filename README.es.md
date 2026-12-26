# 🐼 OpenPanda

**No es otra IA: es la que coordina a todas tus IA.**

Dile a Panda qué necesitas. Reparte el trabajo entre tus equipos y agentes existentes, exige aprobación humana y verificación independiente, y te devuelve el resultado.

Autoalojado · P2P directo · sin relé del proveedor · ~40 MB RSS · macOS / Linux / Windows

[English](README.md) · [简体中文](README.zh-CN.md) · [日本語](README.ja.md) · [Español](README.es.md) · [Deutsch](README.de.md)

[Sitio web](https://xustalis.github.io/OpenPanda/) · [Documentación](docs/README.md)

[![Release](https://img.shields.io/github/v/release/Xustalis/OpenPanda?label=release&color=blue)](https://github.com/Xustalis/OpenPanda/releases)
[![License: AGPL v3](https://img.shields.io/badge/License-AGPL_v3-blue.svg)](LICENSE)
![Go](https://img.shields.io/badge/Go-%E2%89%A51.26-00ADD8)
![Python](https://img.shields.io/badge/Python-%E2%89%A53.10-3776AB)
![Platforms](https://img.shields.io/badge/plataformas-macOS%20%7C%20Linux%20%7C%20Windows-lightgrey)
![Memory](https://img.shields.io/badge/Memoria%20RSS-~40MB-brightgreen)
![No Cloud Relay](https://img.shields.io/badge/Relay%20Cloud-Ninguno-success)

---

## ▶ Demo

![Flujo multidispositivo de 50 segundos de OpenPanda](site/media/openpanda-demo.gif)

1. **El cuello de botella** — saltar entre varias ventanas de IA y máquinas distintas a mano, y comprobar después si un «hecho» pasó realmente las pruebas.
2. **Una sola entrada, despacho en paralelo** — entrega una orden compuesta a OpenPanda; descompone el plan y reparte etapas en paralelo entre nodos en línea.
3. **Aprobación y verificación** — las acciones de riesgo se detienen para aprobación humana y la salida se separa de la verificación independiente antes de cerrar la tarea.

---

## ⚡ ¿Por qué OpenPanda?

Ya utilizas Claude Code, Codex, OpenCode u otros agentes de terminal. Cada uno vive atrapado en una terminal de una sola máquina y ninguno verifica de forma independiente si una entrega realmente superó las pruebas. Si tu agente actual cubre todo el trabajo, sigue usándolo. Añade OpenPanda cuando la tarea cruce máquinas y herramientas que administras y quieras mantener **criterios claros → ejecución multidispositivo → verificación independiente** dentro de un mismo encargo.

OpenPanda separa estrictamente *devolver una salida* de *superar la verificación*:

- **Bloquea acciones irreversibles** — los pasos reversibles corren solos; las operaciones destructivas o externas esperan aprobación humana bajo sandbox del SO.
- **No cierra trabajo sin verificar** — las ejecuciones sin evidencia no pasan a `done` en silencio; los fallos se reenvían con su causa adjunta.
- **Resiste cortes de red** — los enlaces P2P operan en tu propia red sin relé del proveedor; las interrupciones se amortiguan y reanudan sin perder el estado.

```
┌─────────────────────────────────────────────────────────────┐
│                      Tú: Una sola orden                     │
│             (TUI Terminal / Consola Web / CLI)              │
└──────────────────────────────┬──────────────────────────────┘
                               │
                  ┌────────────▼────────────┐
                  │     🐼 OpenPanda        │
                  │   Enrutar, orquestar,   │
                  │   verificar y asegurar  │
                  └────────────┬────────────┘
                               │ Enlaces P2P directos (WS + UDP sellado, sin nube)
     ┌─────────────────────────┼─────────────────────────┐
     │                         │                         │
┌────▼──────────────┐   ┌──────▼────────────┐   ┌────────▼────────────┐
│  MacBook (Worker) │   │  Servidor Linux   │   │  Raspberry Pi / SBC │
│  - Claude Code    │   │  - Codex / Docker │   │  - Demonios 24/7    │
└───────────────────┘   └───────────────────┘   └─────────────────────┘
```

**Adaptadores incluidos:** Claude Code, OpenAI Codex, OpenCode, Grok Build, DeepSeek Harness, Antigravity, Hermes, Pi, ZCode, OpenClaw, además de un puente genérico para cualquier CLI stdin/stdout sin interfaz gráfica.

---

## 🚀 Inicio rápido

Instala el binario estático único de Go (~40 MB RSS, sin dependencias externas):

```bash
# macOS / Linux
curl -fsSL https://raw.githubusercontent.com/Xustalis/OpenPanda/main/scripts/install.sh | sh

# macOS (Homebrew)
brew install Xustalis/openpanda/openpanda
```

Windows (PowerShell): `irm https://raw.githubusercontent.com/Xustalis/OpenPanda/main/scripts/install.ps1 | iex`

Inicializa y arranca:

```bash
panda init      # detecta hardware y agentes instalados; guía la configuración del modelo
panda           # TUI interactiva de terminal
panda web       # consola web local
```

Empareja un segundo equipo en tu red:

```bash
panda pair <peer-address>   # confirma el código corto en el equipo B con `panda pair confirm`
```

Desde el código fuente: `git clone` y `make build` (Go ≥ 1.26.12, sin CGO). Actualización en sitio: `panda update`.

---

## ✨ Capacidades

### Orquestación y verificación
- **Clasificación de intención y planes persistentes** — distingue charla, consultas locales y trabajo ejecutable; los planes requieren confirmación antes de ejecutarse y los objetivos se reanudan entre rondas.
- **Supervisión y contratos de aceptación** — juzga la finalización según los comandos ejecutados y checks declarados (`panda task add --accept`), separando `done`, `unverified` y `blocked`.
- **Failover multimodelo y disyuntores** — gestiona varios proveedores por nodo con cambio automático ante cuota/401/403, detección de bucles y configuración en caliente por agente.
- **Ejecución paralela multi-harness** — `panda task add --agents a,b --mode parallel` lanza una orden a varios agentes; las tareas paralelas en el mismo proyecto usan worktrees aislados por ruta.
- **Aprobación por niveles y sandbox del SO** — las acciones irreversibles esperan confirmación; sandbox estricto, listas de red permitidas y redacción de secretos en cada ejecución.

### Malla P2P multidispositivo
- **Descubrimiento LAN y emparejamiento por código** — identidad Ed25519, admisión por huella y cifrado AEAD por sesión sobre WebSocket + UDP sellado con atravesamiento NAT.
- **Enrutamiento por tarjeta de capacidades y fijación estricta** — cada nodo anuncia hardware y herramientas; `--nodes` fija un destino exacto y `--preferred` permite respaldo registrado.
- **Worktree viajero y relé multisalto** — las tareas de archivos llevan su checkout al nodo ejecutor y recuperan artefactos fragmentados y reanudables a través de saltos intermedios.
- **Zonas de confianza y drivers de actuadores** — niveles `mesh`, `guarded` y `open` por par; drivers de referencia para captura de pantalla, entrada GUI, cámara, micrófono, servo, notificaciones y MCU serie.

### Memoria, habilidades e interfaces
- **Memoria en dos capas y habilidades autoevolutivas** — separa preferencias de usuario (`USER.md`) de hechos del proyecto (`MEMORY.md`), con árboles de sesión (`/fork`), compactación automática y `SKILL.md` (`panda skill hub`).
- **Memoria curada por niveles** — lo que Panda sabe de ti, de sí mismo, del mundo y de cada proyecto vive como Markdown legible en un Vault; el consolidador es su único escritor habitual y el registro de eventos es la verdad que hay debajo.
- **Recuperación híbrida** — vectores más BM25 con decaimiento temporal, importancia y diversidad, expansión de consultas y un salto por el grafo de relaciones; ninguna tabla de palabras clave decide nada.
- **Trabajo autónomo en tres niveles** — borrador, encolar o ejecutar según el propósito, con su modelo, presupuesto y horario; una fuente contaminada se limita a ejecución aislada y cada acción pasa por el mismo núcleo de autorización que una conversación.
- **Compañero vivo, calendario causal y círculo de pares** — cada nodo tiene nombre y una breve presentación; el chat silencioso del compañero, los grupos de calendario con detección de conflictos y deshacer durante 24 horas, el uso compartido con consentimiento, la deduplicación de avisos y el chat grupal entre varios Panda funcionan sobre la malla cifrada, con una vista móvil centrada en voz.
- **Múltiples puntos de entrada** — TUI Bubble Tea, Consola Web sin configuración (SSE en vivo, topología, kanban, Web Push), CLI programable (`panda ask`), servidor stdio `panda mcp`, y `panda rpc` / `panda voice` experimentales.

---

## 🛠️ Referencia rápida de CLI

| Comando | Descripción |
|---|---|
| `panda` | Iniciar la TUI interactiva en terminal |
| `panda ask "<query>"` | Consulta, herramienta o despacho en un paso (`--agents a,b --mode parallel`) |
| `panda web` | Iniciar la consola web y abrir el navegador (`--lan` para compartir en LAN) |
| `panda model` | Registro multimodelo: `status`, `add`, `switch`, `test` |
| `panda nodes` | Listar nodos en línea y capacidades; `nodes trust <id> mesh\|guarded\|open` |
| `panda pair` | Emparejar un equipo en la LAN mediante código corto |
| `panda queue` | Inspeccionar tareas pendientes, activas y en revisión (`--watch`) |
| `panda approve <id>` | Aprobar una acción Tier-2 pendiente |
| `panda plan run <file.yaml>` | Ejecutar pipelines multietapa y multidispositivo (`plan example`) |
| `panda task artifact <id>` | Listar o extraer artefactos de salida (`--list`, `--file`, `--out`) |
| `panda session` | Listar, bifurcar y reanudar sesiones (`session tree`) |
| `panda card` | Mostrar, reescanear y editar la tarjeta de capacidades del nodo |
| `panda skill` | Explorar, importar e instalar habilidades `SKILL.md` |
| `panda mcp` · `panda rpc` | Exponer herramientas vía MCP stdio · interfaz NDJSON |
| `panda update` | Comprobar actualizaciones o autoactualizarse en sitio |
| `panda doctor` | Diagnosticar PATH, configuración, adaptadores y base de datos |

---

## 🏗️ Arquitectura

```
┌─────────────────────────────────────────────────────────────┐
│ cmd/panda      TUI Terminal · Consola Web · CLI · Voz       │
├─────────────────────────────────────────────────────────────┤
│ askengine      Clasificación de intención · herramientas    │
│ entry/plan     Construcción de prompts · descomposición     │
│ commander      Ejecución 3 niveles: Native · Agent · Manual │
│ defense        Aprobación · disyuntores · antibucles        │
│ memory/skills  Memoria en 2 capas + SKILL.md autoevolutivos │
├─────────────────────────────────────────────────────────────┤
│ sessions       Árboles de sesión · fork · compactación      │
│ auth/updater   OAuth (PKCE) · autoactualización             │
│ scheduler      Puntuación por capacidades · rutas latencia  │
│ trust          Zonas de confianza por par (mesh/guarded/open)│
│ bus/ledger     WS + UDP sellado · AEAD por sesión ·         │
│                identidad Ed25519 · tarjetas de capacidades  │
│ artifact       Paquetes de salida fragmentados y reanudables│
│ security       Sandbox SO · listas de red · redacción       │
│ storage        SQLite en Go puro (modo WAL)                 │
└─────────────────────────────────────────────────────────────┘
```

---

## 📊 Estado del proyecto

| Línea | Descripción | Estado |
|---|---|---|
| **Entrega de tareas** | Despacho a agentes instalados, seguimiento, recuperación segura y entrega con verificación independiente | Prioridad v0.1.x |
| **Colaboración multidispositivo** | Enrutamiento y planificación en malla P2P (AEAD por sesión, emparejamiento, zonas de confianza, relé multisalto, worktrees paralelos) | ✅ Publicado en v0.1.x |

El detalle capacidad por capacidad (verificado, solo compilado y límites conocidos) está en [docs/status.en.md](docs/status.en.md); los cambios pendientes en [CHANGELOG.es.md](CHANGELOG.es.md).

---

## 📜 Historial de versiones

De la más reciente a la anterior. Las notas completas están en [CHANGELOG.es.md](CHANGELOG.es.md).

| Versión | Tema |
|---|---|
| **v0.2.1** — "Cynosure" | Configuración inicial con agente vivo (detección de entorno, razonamiento SSE, plano en vivo y tema instantáneo), rediseño de Tareas y colaboración, mejoras en exploración/borradores y arreglo DTN. |
| **v0.2.0** — "Cynosure" | Niveles de memoria curada con compuerta de origen, agenda autónoma (`tempo: light` por defecto) y bandeja silenciosa, Living Partner, círculo y grupos entre nodos, consola renovada (esquema 105). |
| **v0.1.7** — "Constellation" | Objetivos persistentes entre rondas, planes con confirmación previa, TaskSync con autorización de dispositivos y entregas firmadas (esquema 77). |
| **v0.1.6** — "Constellation" | Integridad de finalización y recuperación, contratos de etapa, ruta crítica, descubrimiento de relés Claude Code, fijación estricta de nodos, consola unificada, Go 1.26.11. |
| **v0.1.5** — "Constellation" | Interruptor único `network.exposure_mode` (loopback por defecto), etiqueta explícita `verification: unverified`, ruta rápida local, configuración en caliente por agente, sitio de nueve páginas. |
| **v0.1.4** — "Constellation" | Exploración determinista del workspace, juicio de cierre basado en evidencia, clarificación estructurada, panel acoplado en consola, servicio de inicio automático, hooks de ciclo de vida. |
| **v0.1.3** — "Constellation" | Reconexión SSE estable y líneas temporales por cursor, ventana de gracia previa a la primera salida, migración aditiva de índice (v65). |
| **v0.1.2** — "Constellation" | Cinco modos de permiso (`auto`/`manual`/`accept-edits`/`plan`/`bypass`), comprobaciones `panda task add --accept`, registro de modelos por conexión, corrección de PATH en inicio automático. |
| **v0.1.1** — "Constellation" | Clientes nativos OpenAI Responses y Google Gemini, paridad de equipo/nodo en CLI/TUI, escrituras atómicas entre procesos, sandbox estricto, límites de flujo en consola. |
| **v0.1.0** — "Constellation" | Primera versión estable con instaladores reforzados, extracción de artefactos multisalto, fijación de identidad, denegación estricta de secretos, dictado en consola y modelos fijos por agente. |
| **v0.0.12** (vista previa) — "Constellation" | Worktrees paralelos en el mismo proyecto, guiado en vivo (`/queue`/`/inject`), consola consolidada Control/Workspace/Profile, concesiones entre procesos. |
| **v0.0.11** — "Rendezvous" | AEAD negociado por sesión, `panda pair` estilo Bluetooth, balizas firmadas, plano de datos multisalto, drivers computer-use (`screen_capture`/`gui_input`), artefactos recuperables. |
| **v0.0.10** — "Apoapsis" | Descubrimiento LAN con admisión por huella y TOFU, delegación con worktree viajero, drivers de actuadores, árboles de sesión, `panda rpc`, OAuth, sandbox SO, doble licencia AGPL-3.0. |
| **v0.0.9** (estable) — "Periapsis" | Transporte híbrido WS + UDP sellado/DTN, NAT hole punching, enrutamiento por latencia, identidad Ed25519, compilaciones lite, aprobaciones recordadas. |
| **v0.0.8** (base estable) | Base de orquestación multiagente en un solo equipo: clasificación de intención, despacho, supervisión, failover de modelos y aprobación por niveles. |

---

## 🗺️ Hoja de ruta

| Versión | Tema |
|---|---|
| **v0.0.x** — el núcleo | Base completada: malla P2P, emparejamiento, AEAD por sesión, zonas de confianza, delegación con worktree, drivers de actuadores, árboles de sesión y sandbox del SO. |
| **v0.1.x** — entrega de tareas | **La tarea sigue siendo la misma aunque cambie el equipo que la ejecuta.** Prioridad en despacho por capacidad, recuperación segura y entrega verificada. Véase [docs/product.en.md](docs/product.en.md). |
| **v0.2.x** — autoevolución | **OpenPanda itera sobre sí mismo.** Parches producidos por agentes vía build → gate → merge humano, self-builds firmados por el nodo y `self_evolution.mode` con respaldo firmado. |

---

## 🔭 Visión

Creemos que la AGI no vivirá únicamente como un cerebro monolítico en un centro de datos en la nube, sino en la colaboración entre los nodos y dispositivos que pertenecen a cada persona. Hoy OpenPanda se centra en hacer fiable ese ciclo local de ejecución y verificación en las máquinas que ya administran los desarrolladores. Las redes intermitentes y de espacio profundo (DTN) ilustran el mismo problema en su extremo: nodos heterogéneos con enlaces que van y vienen. Es una visión a largo plazo, no un despliegue compatible ni una prueba en órbita.

---

## 📚 Documentación

La documentación completa está en [`docs/`](docs/README.md): [dirección de producto](docs/product.en.md), [estado del proyecto](docs/status.en.md), [guía de instalación](docs/install.en.md), [FAQ](docs/faq.en.md), [protocolo del bus](docs/protocol.en.md) y [guía de ejecución de agentes](docs/agent-execution.es.md) (5 idiomas).

---

## 🤝 Contribuir

1. Consulta [CONTRIBUTING.es.md](CONTRIBUTING.es.md), [SECURITY.es.md](SECURITY.es.md) (texto canónico: [SECURITY.md](SECURITY.md)) y [CODE_OF_CONDUCT.es.md](CODE_OF_CONDUCT.es.md).
2. Ejecuta `make gate` en local antes de abrir un Pull Request.
3. Las contribuciones no triviales requieren asentir al [CLA](CLA.es.md) (documentación y `adapters/` están exentos).

---

## 📄 Licencia

OpenPanda se distribuye bajo doble licencia:

- **Comunitaria** — [GNU Affero General Public License v3.0 o posterior](LICENSE) (`AGPL-3.0-or-later`)
- **Comercial** — licencia propietaria para integración en código cerrado u oferta alojada; consulta [COMMERCIAL.es.md](COMMERCIAL.es.md)

Consulta [LICENSING.md](LICENSING.md) para avisos de marca y versiones previas bajo MIT. El uso está sujeto a [TERMS.es.md](TERMS.es.md) ([English](TERMS.md)).
