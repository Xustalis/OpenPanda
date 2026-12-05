# 🐼 OpenPanda

**No es otra IA: es la que coordina a todas tus IA.**

Dile a Panda qué necesitas. Reparte el trabajo entre tus equipos y agentes existentes, exige aprobación y verificación independiente, y te devuelve el resultado.

[English](README.md) · [简体中文](README.zh-CN.md) · [日本語](README.ja.md) · [Español](README.es.md) · [Deutsch](README.de.md)

[![Release](https://img.shields.io/github/v/release/Xustalis/OpenPanda?label=release&color=blue)](https://github.com/Xustalis/OpenPanda/releases)
[![License: AGPL v3](https://img.shields.io/badge/License-AGPL_v3-blue.svg)](LICENSE)
![Go](https://img.shields.io/badge/Go-%E2%89%A51.26-00ADD8)
![Python](https://img.shields.io/badge/Python-%E2%89%A53.10-3776AB)
![Platforms](https://img.shields.io/badge/plataformas-macOS%20%7C%20Linux%20%7C%20Windows-lightgrey)
![Memory](https://img.shields.io/badge/Memoria%20RSS-~40MB-brightgreen)
![No Cloud Relay](https://img.shields.io/badge/Relay%20Cloud-Ninguno-success)

## Cuándo usar Panda

Los agentes de IA ya saben ejecutar trabajo real, pero las personas siguen atrapadas copiando errores entre ventanas, vigilando varias máquinas y comprobando si un «hecho» pasó realmente las pruebas. Si tu agente o harness actual resuelve todo el trabajo, sigue usándolo. Añade Panda cuando la tarea cruce equipos y herramientas que administras y quieras mantener **criterios claros → ejecución multidispositivo → verificación independiente** dentro de un mismo encargo.

OpenPanda separa *devolver una salida* de *superar la verificación*: las acciones irreversibles esperan aprobación humana, las ejecuciones sin pruebas no se cierran en silencio y los cortes de red se amortiguan y reanudan sin perder el estado. La [prioridad de v0.1.x](docs/product.en.md) es hacer fiable ese ciclo completo sin ningún relé ni planificador alojado por el proveedor.

## ▶ Demo multidispositivo de 50 segundos

![Vista previa de 50 segundos del flujo multidispositivo de OpenPanda](site/media/openpanda-demo.gif)

[Vídeo completo de 50 segundos (MP4, 6.5 MB)](site/media/openpanda-demo.mp4) · [Captura de la consola](site/media/console-task.webp) · [Fotograma de la terminal](site/media/terminal-ask.webp)

Tres actos en 50 segundos: (1) el cuello de botella diario de coordinar varias ventanas de IA y máquinas a mano; (2) entregar una tarea compuesta a OpenPanda desde una sola entrada para descomponerla y despacharla en paralelo a varios nodos en línea; (3) cerrar el ciclo con aprobación humana en acciones de alto riesgo y evidencia de verificación independiente antes de dar la tarea por terminada.

---

## ⚡ ¿Por qué OpenPanda?

Los asistentes de codificación de IA actuales (**Claude Code, OpenAI Codex, Grok Build, OpenCode**) son increíblemente potentes, pero están **atrapados dentro de un único terminal en una única máquina**.

En la práctica, tu flujo de trabajo diario abarca máquinas heterogéneas:
- Un **portátil ligero** donde escribes ideas y revisas cambios.
- Una **estación de trabajo o servidor Linux** con GPU y CPU potentes para compilaciones pesadas, Docker y entrenamiento.
- Una **Raspberry Pi o SBC** que maneja demonios 24/7 y hardware IoT.

**OpenPanda es el orquestador que faltaba.** No reemplaza tus agentes CLI favoritos: los **contrata**:

```
┌─────────────────────────────────────────────────────────────┐
│                      Tú: Una sola orden                     │
│               (TUI Terminal / Consola Web / Voz)            │
└──────────────────────────────┬──────────────────────────────┘
                               │
                  ┌────────────▼────────────┐
                  │     🐼 OpenPanda OS     │
                  │   Enrutar, orquestar,   │
                  │   verificar y asegurar  │
                  └────────────┬────────────┘
                               │ Enlaces P2P directos (WS + UDP sellado, sin nube)
     ┌─────────────────────────┼─────────────────────────┐
     │                         │                         │
┌────▼──────────────┐   ┌──────▼────────────┐   ┌────────▼────────────┐
│  MacBook (Worker) │   │  Servidor Linux   │   │  Raspberry Pi / SBC │
│  - Pruebas rápidas│   │  - Builds pesados │   │  - GPIO / Sensores  │
│  - Claude Code    │   │  - Codex / Docker │   │  - Demonios 24/7    │
└───────────────────┘   └───────────────────┘   └─────────────────────┘
```

Das una instrucción desde **cualquier** dispositivo. OpenPanda analiza la tarea, la delega a la máquina con los recursos y herramientas adecuados, supervisa la ejecución del agente, valida los resultados y te devuelve el resultado en tiempo real.

---

## 🔧 Novedades de v0.1.7

Los objetivos se reanudan entre rondas y los planes requieren confirmación antes de ejecutarse. TaskSync incorpora autorización de dispositivos y entregas firmadas. La base de datos se actualiza automáticamente al esquema 77.

## 🔧 Novedades de v0.1.6

Publicado en v0.1.6. Un solo hilo: una ejecución es honesta sobre lo que terminó — la finalización, la recuperación y los contratos de etapa siguen el trabajo que la máquina hizo realmente.

- **Integridad de finalización y recuperación** — aprobar no termina trabajo que ya se sabe incompleto, un bloqueo externo exige cambiar las entradas y una ejecución parcial o interrumpida no se declara exitosa ni se repite en silencio con otro agente. La recuperación nombra su estrategia y los puntos de control nativos sobreviven a la continuación acotada.
- **Contratos por etapa y ruta crítica** — una etapa lleva `acceptance`, `success_definition`, `tools_policy`, `max_turns` y un resultado `blocked` a través de la conversión del plan; las ramas locales independientes se ejecutan en paralelo y las etapas listas se ordenan con una heurística de ruta crítica ponderada.
- **Relés de Claude Code, ejecuciones de solo lectura y evidencia** — el descubrimiento lee en modo solo lectura la lista de proveedores de CC Switch mientras el despacho conserva el endpoint nativo del nodo; una tarea declara si puede escribir y las preguntas sobre el repositorio exigen evidencia del código.
- **Un pin de dispositivo sigue siendo un pin** — `--nodes`, el selector de la consola y `task_submit.node` fijan el nodo de forma dura; `--preferred` sigue siendo una pista blanda que retrocede dejando `route_fallback`, y un handshake fallido indica si discrepó el secreto, el reloj o la identidad.
- **Una sola superficie de consola y Go 1.26.11** — conversaciones laterales, resumen y notificaciones comparten una superficie; el mínimo de toolchain sube para evitar GO-2026-6859. Configuración, datos almacenados y protocolo no cambian, y el esquema sigue en v67 — sin migración y sin tramas nuevas.

## 🔧 Novedades de v0.1.5

Publicado en v0.1.5. Un solo hilo: ninguna superficie afirma más de lo que la máquina hizo: ni el enlace, ni el veredicto, ni la respuesta.

- **El alcance del nodo es un solo interruptor** — `network.exposure_mode` (`loopback` · `lan` · `public`; las configuraciones anteriores a 0.1.5 se leen como `legacy`) reescribe `listen_addr`, `panel_addr`, `udp_listen` y `discovery_*` al cargar, así que `panda doctor`, la tarjeta de capacidades y los sockets reales no pueden contradecirse. Una instalación nueva solo escucha en loopback, y `public` se niega a cargar sin un `shared_secret` y un `panel_token` estables.
- **El trabajo sin comprobar lo dice** — una ejecución de agente sin supervisor ni contrato lleva `verification: unverified` en vez de un `done` a secas; una que no dejó salida ni archivos cambiados pasa a revisión, y un resultado delegado cuyas comprobaciones quedaron en el origen se marca igual.
- **Las peticiones pequeñas se ejecutan en local** — «abre la consola web», «inicia el servicio web» o «mira el estado» encajan en una tabla cerrada de mensaje completo y ejecutan este binario directamente: 45 s de tope, sin shell, argv solo desde la tabla. Las preguntas y las peticiones compuestas siguen por la ruta de tareas, y un fallo local también vuelve a ella.

- **Un sitio de producto de nueve páginas** — resumen, capacidades, documentos, descarga, historial, estado, seguridad, comunidad y FAQ, con capturas reales de la consola y una grabación de 81 s en lugar de un dibujo.
- **La ejecución de agentes se configura en caliente** — `routing.agent_models`, `routing.subagent_models`, `routing.agent_concurrency` y los límites de delegación se validan, se editan en Ajustes → Ejecución y llegan al motor en marcha sin reiniciar; [`docs/agent-execution.md`](docs/agent-execution.md) está en cinco idiomas.
- **Los bucles de herramientas largos caben en la ventana de contexto** — un resultado se limita a 12.000 runes y la conversación completa a 12.000–64.000, con recuperación específica para el desbordamiento y contención de panics. Las rondas de ask se persisten (esquema v67), la entrega de resúmenes se reintenta y el transporte stdio de MCP está acotado y redactado.
- **Sandbox y emparejamiento tienen entradas claras** — `sandbox.mode` se escribe desde Ajustes, `/sandbox` y `panda config sandbox get|set` actualizando a la vez la configuración, la configuración viva y la política de proceso; las solicitudes de emparejamiento aparecen en la consola, la TUI y `panda status`, y el descubrimiento LAN explica por qué la lista de pares está vacía.
- **Editar memoria es seguro** — diarios, aislamiento de la búsqueda, versiones con bloqueo optimista y procedencia del grafo se reforzaron en una sola pasada.

## 📊 Estado del proyecto

| Línea | Descripción | Estado |
|---|---|---|
| **Orquestación multiagente** | Contratar y dirigir varios agentes de terminal: despacho, supervisión, conmutación por error, aprobación | ✅ Enfoque actual |
| **Colaboración multidispositivo** | Enrutado y planificación de tareas entre nodos sobre una malla P2P | ✅ Publicado hasta v0.1.6: AEAD por sesión, emparejamiento tipo Bluetooth, niveles de confianza, relevos multi-salto y ejecución paralela del mismo proyecto mediante ámbitos de ruta y worktrees aislados |

El detalle por capacidad —qué está verificado, qué solo compilado y los límites conocidos— está en [estado del proyecto](docs/status.md); lo fusionado tras la etiqueta se lista en `[Unreleased]` de [CHANGELOG.md](CHANGELOG.md).

## 🌟 ¿Qué puede hacer OpenPanda?

### 1. 🌐 Colaboración multidispositivo P2P heterogénea
- **Estado multidispositivo (publicado hasta v0.1.6)**: AEAD por sesión, emparejamiento estilo Bluetooth, niveles de confianza, retransmisión multisalto y ejecución paralela en el mismo proyecto mediante ámbitos de ruta y worktrees aislados.
- **Descubrimiento LAN + emparejamiento estilo Bluetooth**: Los nodos se encuentran en la LAN con admisión confirmada por huella; `panda pair` incorpora un dispositivo con un código corto confirmado en ambos extremos, y `panda nodes verify` fija la clave Ed25519 de cada par.
- **Tarjetas de capacidad dinámicas**: Cada nodo declara su perfil de hardware (CPU, GPU, RAM, SO) y herramientas disponibles.
- **Enrutamiento inteligente de tareas**: Asigna compilaciones pesadas a servidores potentes y tareas de sensores a placas de bajo consumo según capacidad medida; `panda nodes drain` retira un nodo para mantenimiento.
- **Delegación con worktree**: Una tarea de archivos delegada a otro nodo lleva su checkout allí y trae el resultado de vuelta.
- **Malla multisalto**: Los pines estrictos (`--preferred`, `node:` de etapa) y el plano de datos de contexto/artefactos enrutan a través de varios relevos en una malla parcial: un nodo a dos saltos se direcciona mediante el estado de enlaces difundido, y un ejecutor que no alcanza el origen obtiene su snapshot e insumos por el salto que le entregó la tarea.
- **Despacho de actuadores**: Las tareas pueden accionar actuadores físicos en el nodo que posee el hardware; `drivers/` incluye siete drivers de referencia (servo, micrófono, cámara, notificación, MCU serie, captura de pantalla, entrada GUI), con variantes `.ps1` para el trío de escritorio, así que los nodos Windows de serie no necesitan git-bash.
- **Par computer-use**: Un nodo con sesión de escritorio anuncia `hardware:screen_capture` (capturar la pantalla) y `hardware:gui_input` (clic, teclear, tecla, scroll — tier 2 porque un clic no se puede deshacer), así el agente de esa máquina ve y conduce su GUI; los demonios sin cabeza nunca presumen una pantalla que no pueden ver. El contenido de pantalla solo viaja entre nodos de confianza mesh.
- **Artefactos recuperables**: Lo que una tarea produce (una captura, un informe) se empaqueta y regresa a ti: `panda task artifact <id>` lo lista y extrae, y la consola previsualiza imágenes y texto en línea.
- **Malla P2P privada**: Comunicación directa por WebSocket autenticado (cifrado AEAD por conexión negociado en el hello firmado) y plano de datos UDP cifrado con atravieso NAT. Tu código y memoria nunca salen de tus dispositivos.
- **Zonas de confianza**: Cada par lleva un nivel fijado por el operador (`panda nodes trust <id> mesh|guarded|open`) que limita lo que una tarea delegada puede exponerle y cómo se admite el trabajo entrante desde él; el contenido de pantalla es exclusivo de mesh de extremo a extremo — degradar la confianza corta una transferencia de pantalla en pleno vuelo.

### 2. 🤖 Orquestación universal de agentes y failover automático
- **Adaptadores listos para usar**: Diez adaptadores dedicados (Claude Code, OpenAI Codex, OpenCode, Grok Build, DeepSeek Harness, Antigravity, Hermes, Pi, OpenClaw y ZCode). Un puente genérico configurable permite usar cualquier otro CLI sin interfaz.
- **Registro multimodelo y failover transparente**: `panda model add|switch|test` gestiona varios proveedores por nodo tras un cortacircuitos de salud; si un agente agota su cuota o fallan sus credenciales (401/403), se inyecta automáticamente un modelo alternativo y la tarea continúa.
- **Ejecución multiharness**: `panda task add --agents a,b --mode parallel` reparte una instrucción a varios agentes como un plan y recoge los veredictos.
- **Trazabilidad total en tiempo real**: Visualiza comandos bash, ediciones de archivos y llamadas a herramientas en tu terminal o navegador.
- **Tablón de mensajes entre hermanos** (experimental): Las tareas que comparten un plan o un padre intercambian notas breves (una línea de estado, un hallazgo, un puntero a archivos producidos) en un tablón de ranuras acotado; cada agente lee lo publicado por sus pares en su siguiente ronda en lugar de bloquearse esperando sus resultados, y un presupuesto por episodio evita que el canal se vuelva ruido.

### 3. 🛡️ Seguridad autónoma y aprobación humana (Human-in-the-Loop)
- **Evaluación de riesgos por niveles**: Las tareas reversibles (leer código, compilar, ejecutar tests) se completan de forma autónoma.
- **Puertas de aprobación interactivas**: Las acciones irreversibles (`git push`, modificar bases de datos, borrar archivos) se pausan para tu confirmación explícita.
- **Disyuntores y prevención de bucles**: Detección activa de ciclos infinitos para evitar el consumo innecesario de tokens.

### 4. 🧠 Memoria de doble capa y habilidades evolutivas
- **Aislamiento estricto**: Las preferencias personales (`USER.md`) están separadas del contexto del proyecto (`MEMORY.md`).
- **Habilidades en automejora**: Crea y refina guías de procedimientos `SKILL.md` que se vuelven más inteligentes con el uso.
- **Skills Hub y descubrimiento autónomo**: Un catálogo curado sin conexión (`panda skill hub`), importación desde ruta, URL o archivo (`panda skill import`), y un asistente que encuentra e instala la habilidad que una tarea necesita mientras se ejecuta.
- **Delegación contextual**: Al transferir una tarea entre máquinas, la memoria del proyecto viaja con ella.

### 5. 🖥️ Interfaces unificadas e incrustación
- **TUI interactiva de terminal**: Construida con Bubble Tea, con modo de pantalla alternativa a pantalla completa, navegación por teclado, asistente de primer arranque, progreso en vivo y redirección en marcha; `PANDA_CLASSIC_REPL=1` conserva el REPL de línea clásico.
- **Consola Web integrada**: Tablero Kanban, streaming en tiempo real vía SSE, gestión de habilidades, cancelación de sesiones y login automático; `panda web --lan` la comparte en la LAN tras un token efímero, con notificaciones Web Push.
- **Entrada por voz** (experimental): `panda voice` ejecuta el bucle despertar → transcribir → despachar → hablar a través de los scripts sidecar incluidos en `extensions/voice` (requiere sus propias dependencias Python).
- **CLI para scripts**: Comandos rápidos como `panda ask` para integrar en scripts y pipelines.
- **Autoactualización**: `panda update check|apply` (o `panda upgrade`) prueba un binario preparado y lo intercambia en el sitio.
- **Árboles de sesión con bifurcación**: `panda session fork <id> --at N` bifurca la conversación en cualquier turno; en un repositorio, el worktree hijo se ramifica desde la rama del padre y hereda el código producido. `panda session tree` muestra la familia; `/fork` hace lo mismo en REPL/TUI.
- **Compactación automática**: El historial desbordado se pliega en un resumen corriente escrito por el modelo en vez de descartarse; el hilo almacenado permanece íntegro.
- **`panda mcp`**: Expone las herramientas propias del nodo (tareas, memoria, habilidades…) como un servidor MCP sobre stdio, de modo que cualquier agente que hable MCP puede manejar el nodo por el protocolo estándar.
- **`panda rpc`** (experimental): Superficie de incrustación NDJSON sobre stdio (`status`, `ask` en streaming, `session.*`); `scripts/panda_rpc.py` es un cliente de referencia solo-stdlib.
- **OAuth de suscripción** (experimental): `panda auth login anthropic` inicia sesión en Claude Pro/Max vía PKCE con refresco transparente del token.

### 6. 🪶 Ultraligero (~40MB de memoria en reposo)
- Binario estático único en Go puro (SQLite en modo WAL).
- Funciona sin esfuerzo en una SBC de 20 \$ (Raspberry Pi) o en servidores potentes.

---

## 📦 Instalación

**macOS / Linux:**
```bash
curl -fsSL https://raw.githubusercontent.com/Xustalis/OpenPanda/main/scripts/install.sh | sh
```

**macOS (Homebrew):**
```bash
brew install Xustalis/openpanda/openpanda
```

**Windows (PowerShell):**
```powershell
irm https://raw.githubusercontent.com/Xustalis/OpenPanda/main/scripts/install.ps1 | iex
```

**Desde el código fuente** (Go ≥ 1.26, sin CGO — compila cruzado limpio):
```bash
git clone https://github.com/Xustalis/OpenPanda.git && cd OpenPanda
make build && ./bin/panda init
```

¿Ya lo tienes instalado? `panda update` lo actualiza en el sitio; tus datos se conservan.

## 🚀 Inicio rápido

### Paso 2: Inicializar el nodo

```bash
panda init
```
*El asistente interactivo configura el nombre del nodo, proveedores de modelos (DeepSeek, Claude, OpenAI, Ollama, etc.) y genera la tarjeta de capacidades.*

### Paso 3: Usar OpenPanda

- **Iniciar la TUI de terminal:**
  ```bash
  panda
  ```
- **Iniciar la consola web (abre el navegador automáticamente):**
  ```bash
  panda web
  ```
Elige un proyecto conocido y pide «Ejecuta las pruebas del proyecto, devuelve los fallos y la salida original, sin modificar el código fuente». Revisa los pasos, la salida y la verificación en la conversación original.

### Conectar un segundo dispositivo

1. En el dispositivo A: ejecuta `panda pair <dirección-dispositivo-B>` para iniciar el emparejamiento y mostrar el código.
2. En el dispositivo B: ejecuta `panda pair confirm` para verificar el mismo código y completar el alta.

Prueba la misma tarea en un equipo de compilación emparejado que ya tenga el entorno de pruebas y un agente instalado.

---

## 🛠️ Referencia de comandos

| Comando | Descripción |
|---|---|
| `panda` | Iniciar la TUI interactiva completa de Bubble Tea |
| `panda ask "<consulta>"` | Ejecución directa: responder, ejecutar herramienta o delegar (`--agents a,b --mode parallel` para una corrida multiagente) |
| `panda web` | Iniciar la consola web integrada con inicio de sesión automático (`--lan` para compartirla) |
| `panda voice` | Hablar con el nodo en lugar de teclear (experimental) |
| `panda model` | Registro multimodelo: `status`, `add`, `switch`, `test` |
| `panda nodes` | Listar dispositivos conectados; `nodes trust <id> mesh\|guarded\|open` fija el nivel de un par |
| `panda pair` | Emparejar un dispositivo nuevo por LAN (código corto confirmado en ambos extremos) |
| `panda queue` | Ver tareas pendientes, en ejecución y en revisión (`--watch` para actualización en vivo) |
| `panda approve <id>` | Aprobar una acción irreversible de nivel 2 |
| `panda plan run <archivo.yaml>` | Pipelines multietapa y multidispositivo (`plan example` genera un ejemplo) |
| `panda task board <id>` | Ver los tablones de mensajes entre hermanos que una tarea lee (ámbito plan/padre y sus hijos) |
| `panda task artifact <id>` | Listar o extraer el artefacto de salida de una tarea (`--list`, `--file <ruta>`, `--out <dir>`) |
| `panda session` | Listar, bifurcar y reanudar sesiones (`session tree` muestra la familia) |
| `panda project list` | Gestionar proyectos y contexto del espacio de trabajo |
| `panda card` | Ver, reescanear y editar la tarjeta de capacidades de este nodo |
| `panda skill` | Explorar, importar e instalar habilidades de flujo de trabajo (Hub, URL o archivo) |
| `panda auth login` | Iniciar sesión OAuth en una suscripción de modelo (p. ej. `anthropic`) |
| `panda mcp` · `panda rpc` | Servir las herramientas del nodo por MCP stdio · superficie de incrustación NDJSON |
| `panda update` | Buscar actualizaciones o autoactualizar en el sitio (`upgrade` aplica directamente) |
| `panda doctor` | Diagnóstico de PATH, configuración, adaptadores y base de datos |
| `panda version` | Mostrar la versión del binario |

---

## 🏗️ Arquitectura

La consola web, la TUI y la CLI comparten el motor de tareas. `entry` clasifica la petición, `scheduler` elige un nodo según sus capacidades y la latencia, y `commander` ejecuta una acción nativa, delega en un agente o solicita intervención humana.

`bus` conecta los nodos por WebSocket o UDP cifrado. `ledger` mantiene sus capacidades y `trust` determina qué se puede compartir con cada par. SQLite en modo WAL conserva las tareas y sus eventos.

## 📜 Historial de versiones

Versiones publicadas, de la más reciente a la más antigua. Las entradas completas, con cada corrección, están en [CHANGELOG.md](CHANGELOG.md).

| Versión | Tema |
|---|---|
| **v0.1.7** (actual) — "Constellation" | Los objetivos se reanudan entre rondas y los planes requieren confirmación antes de ejecutarse. TaskSync incorpora autorización de dispositivos y entregas firmadas. La base de datos se actualiza automáticamente al esquema 77. |
| **v0.1.6** — "Constellation" | El parche que obliga a una ejecución a ser honesta sobre lo que terminó: aprobar no cierra trabajo que se sabe incompleto, la recuperación nombra su estrategia en lugar de inferir la seguridad de repetición de un código de salida, y una etapa lleva su contrato de aceptación hasta la conversión del plan. Los relés de Claude Code, incluido CC Switch, funcionan sin clave oficial de Anthropic; las ejecuciones de solo lectura declaran su límite, las respuestas sobre el repositorio aportan evidencia del código, un pin duro de dispositivo se distingue de una preferencia y la consola reúne conversaciones laterales, resumen y notificaciones en una superficie. El mínimo de Go pasa a 1.26.11 por GO-2026-6859. Configuración, datos y protocolo no cambian, y el esquema sigue en v67 — sin migración y sin tramas nuevas. |
| **v0.1.5** — "Constellation" | El parche donde una superficie deja de afirmar más de lo que hizo la máquina: un único `network.exposure_mode` deriva todos los sockets de escucha, así que una instalación nueva solo usa loopback en lugar de enlazar todas las interfaces; una ejecución de agente sin supervisor ni contrato informa `verification: unverified` en vez de un `done` a secas; y una orden directa para la consola o el doctor de este nodo se ejecuta en local, sin llamada al modelo ni fila de tarea. Una ejecución delegada sobrevive a la caída del enlace del par, varios esperadores de una misma tarea reciben el resultado, y la documentación de seguridad y el sitio se reescribieron donde habían dejado de ser ciertos. Configuración, datos y protocolo siguen sin cambios: sin migración y sin nuevas tramas. |
| **v0.1.4** — "Constellation" | El parche que hace verificable el trabajo y unifica la consola: cada ejecución de agente empieza con un mapa determinista del workspace —estado de git, estructura, mezcla de lenguajes, archivos clave y los comandos de build y verificación del propio proyecto— que también alimenta la clasificación, así que el alcance, la duración y los presupuestos de turnos salen del repositorio real; la finalización se juzga por los comandos realmente ejecutados, los resultados de herramientas fallidos y si corrió una entrada de verificación declarada, de modo que un «las pruebas pasan» sin evidencia no es finalización; las tareas largas y de alta complejidad reciben presupuestos de turnos y tiempo acordes, una llamada de herramienta en curso ya no se confunde con un bloqueo, y una ejecución detenida en su tope de turnos continúa la misma sesión con un tope mayor. El modelo de entrada formula hasta cuatro preguntas acotadas antes de despachar una petición grande y ambigua y se detiene en ejecutar / solo lectura / cancelar, y un agente formula las mismas preguntas estructuradas a mitad de ejecución. La consola reúne las superficies laterales del hilo en un solo dock (trabajo sin terminar, archivos referenciados, una página obtenida, un chat lateral de solo lectura), agrupa y descubre cuentas de modelo por conexión, se instala como servicio de usuario y los `hooks` atan cinco bordes de tarea a comandos del operador. La configuración solo gana una sección `hooks` desactivada por defecto: sin migración de schema y sin nuevos fotogramas de protocolo. |
| **v0.1.3** — "Constellation" | El parche que mantiene viva la consola y vivo el trabajo: una consola abierta mientras el portátil se suspende, detrás de un proxy inverso o mirando un nodo ocupado ya no se congela, y observar una ejecución ya no cuesta más que el trabajo observado. Una ejecución larga de un agente que no imprime nada mientras piensa ya no se mata como bloqueada, y la ventana de gracia previa a la primera salida por fin se aplica. El flujo de eventos se reconecta solo y la línea de tiempo de la tarea sigue un cursor en vez de volver a descargarse. La configuración y los datos guardados son compatibles —una migración aditiva de solo índice (v65)— y el protocolo no gana fotogramas. |
| **v0.1.2** — "Constellation" | El parche que da a una conversación una política y a una tarea su propia evidencia: cinco modos de permisos (automático, manual, aceptar ediciones, plan, omitir permisos) viajan con el hilo y con cada especificación de tarea, así que el ejecutor aplica la misma autonomía concedida — plan da al agente la cara de solo lectura, manual detiene cada cambio para una respuesta en primer plano, omitir consiente todo y queda auditado. `panda task add --accept` convierte una definición de éxito en comprobaciones que el orquestador ejecuta, comparando base y final para nombrar una suite que ya estaba roja; el ejecutor rechaza comprobaciones irreversibles o escritas por otro nodo. La consola recibe el mismo cuidado: los paneles del espacio de trabajo ya no se pierden fuera de alcance, el tablero de pendientes añade sin desvío y un agente no instalado no es seleccionable. La configuración y los datos guardados son compatibles —una migración automática (v64) añade las tablas del contrato— y el protocolo no gana fotogramas.También agrupa el registro de modelos por conexión —un endpoint y una clave por cuenta— y da al servicio de inicio automático un PATH usable, para que el daemon lanzado al iniciar sesión encuentre los mismos agentes que una terminal. |
| **v0.1.1** — "Constellation" | El parche que cierra las costuras de la línea de calidad de lanzamiento: el cliente de entrada habla OpenAI Responses y Google Gemini de forma nativa, OpenCode Go / Console se une a los proveedores integrados, la plantilla de un hilo y su fijación de nodo llegan al terminal junto a la consola (`/team`, `/node`, `panda ask --team/--node`, el tablero de pendientes), el presupuesto de despacho sigue al equipo que elegiste en vez de un 3 fijo, las escrituras entre procesos son atómicas tras un bloqueo de archivo, las sondas de adaptador dejan de repetirse y el cortacircuitos de modelos escala, y una tarea puede fijar su propio directorio de trabajo. En seguridad, un proyecto ya no puede convertir una petición autenticada en un visor de todo el disco, `sandbox.mode: strict` se niega a ejecutar sin su backend, y la consola limita los cuerpos de petición, los flujos de eventos y las sondas de agentes. La configuración y los datos guardados no cambian — sin migración de esquema, sin claves renombradas — y el protocolo no añade fotogramas; el único punto incompatible es el plano de datagramas UDP frente a un nodo 0.1.0: actualiza la malla entera. |
| **v0.1.0** — "Constellation" | El primer corte estable de la línea de calidad de lanzamiento y el primero con instaladores reforzados (protección contra degradaciones en todas las rutas, firma del release verificada): el conjunto Constellation con las correcciones de corrección y seguridad de la auditoría de lanzamiento — extracción de artefactos multi-salto a través de relés, los fallos que el modelo declara ya no se registran como completados, el trabajo rechazado vuelve a un origen capaz, fijación de identidad en el hello, admisión acotada de paquetes de proyecto, corrección del plano UDP, denegación de lectura de secretos en modo strict, y las API de hilos/skills de la consola independiente. Verificado en una cadena Mac → relé → nube por WAN, incluido un árbol de proyecto de 3 MiB extraído de extremo a extremo — y desde el primer corte, dictado en la consola (`POST /api/voice/transcribe`), un modelo fijado por agente (`injection.agents`) y paneles de dispositivos en el espacio de trabajo. |
| **v0.0.12** (preliminar) — "Constellation" | La flota dibujada como un solo cielo y los agentes volando en formación: las tareas del mismo proyecto corren en paralelo mediante ámbitos de ruta declarados y worktrees aislados bajo límites de delegación de punta a punta; una tarea en marcha acepta una nota encolada o un steer en vivo, y una pausa por presupuesto de rondas puede continuarse en vez de solo aceptarse o rechazarse. La consola web se consolida en un único lugar de trabajo — cola, planes y proyectos se funden en la página Control, una página de espacio de trabajo dibuja toda la flota como mapa de topología en vivo y despacha turnos directamente al hilo elegido, y una página de perfil responde quién es este nodo y cuánto ha trabajado. Debajo: leases de ejecución entre procesos, recuperación de desborde de contexto, política de tokens por modelo sobre un catálogo actualizado a la generación vigente, autocompletado para PowerShell, pprof en el daemon — y un cerco de ciclo de vida por intento de dispensación que reenruta la custodia vencida, ordena la entrega del outbox tras cortes de enlace y evita que veredictos obsoletos caigan sobre intentos rotados |
| **v0.0.11** — "Rendezvous" | Apretando la propia malla: cifrado AEAD por conexión negociado dentro del hello firmado, `panda pair` estilo Bluetooth, balizas de descubrimiento firmadas e identidades `k:<pub>` estables, fijación de nodos estricta que conserva el destino a través de rutas multisalto, custodia outbox que reenvía veredictos tras cortes de enlace, arbitraje de autoridad del daemon, watchdog de silencio de 240 s, tramas binarias de datos negociadas — y un plano de datos de malla parcial que retransmite contexto y artefactos a lo largo de la cadena de delegación. Este corte además trae el par computer-use (`hardware:screen_capture`, `hardware:gui_input`; drivers POSIX y `.ps1` de Windows, anunciados solo bajo una sesión GUI real), artefactos de tarea recuperables (`panda task artifact`, vista previa en la consola), y una regla de confianza exclusiva de mesh para el contenido de pantalla que sigue los bytes por envíos, pulls y entregas de entrada entre etapas |
| **v0.0.10** — "Apoapsis" | Hacia fuera, a la LAN y al borde: descubrimiento con admisión confirmada por huella y pinning TOFU de claves, tareas de archivo delegadas que viajan con su worktree, el bucle de clarificación, despacho de actuadores con cinco drivers de referencia (MCU serie incluido), el adaptador Pi y un ejecutor generic sin Python — más árboles de sesión con bifurcación, compactación automática, la superficie de incrustación `panda rpc`, OAuth de suscripción, cadenas de eventos/auditoría firmadas, sandbox a nivel de SO y una ronda de rendimiento en régimen. Relicenciado a AGPL-3.0-or-later con licencia comercial dual |
| **v0.0.9** (estable) — "Periapsis" | Arquitectura de transporte híbrido/DTN completada: enrutado mesh ponderado por latencia, bundles DTN sobre el cable, presupuestos de tokens, copias sombra, ruta de actuadores, plano de datagramas UDP con hole punching NAT coordinado por la malla, payloads cifrados, planes de contacto, identidad de nodo Ed25519, compilación lite — más aprobaciones recordadas, atribución de ejecución, un chip de nodo en la barra lateral web y pulido de la CLI cotidiana |
| **v0.0.8** (base estable) | Orquestación multiagente en una sola máquina, plenamente utilizable: clasificación de intención, despacho, bucle de supervisión, failover, aprobación por niveles, política de idioma en prompts |

---

## 🗺️ Hoja de ruta

Hacia dónde va el proyecto. La línea `v0.0.x` del kernel ya está completa y se conserva como contexto.

| Versión | Tema |
|---|---|
| **v0.0.x** — el núcleo | **Pulir el núcleo hasta que cada función entregada quede probada.** Las pistas Experimental maduran a estable mediante validación en flota real — descubrimiento LAN con admisión por huella, emparejamiento + AEAD por sesión, zonas de confianza, el tablero de mensajes entre tareas, árboles de sesión/RPC/OAuth, delegación con worktree viajero, el bucle de clarificación, drivers de actuadores, computer-use y la entrada de voz — más el primer encendido en hardware real de los drivers de referencia; estabilidad, rendimiento y ajuste de casos límite durante todo el ciclo |
| **v0.1.x** · entrega de tareas | **La tarea sigue siendo la misma aunque cambie el equipo que la ejecuta.** Se priorizan la asignación por capacidad, la recuperación segura y la entrega con pruebas y pendientes. Las mejoras de escritorio y red sirven a ese recorrido. |
| **v0.2.x** — autoevolución | **OpenPanda itera sobre sí mismo.** La automodificación llega como conjuntos de parches producidos por agentes a través de un pipeline build → gate → merge humano que coexiste con el canal de releases firmado; los self-builds firmados por el nodo se vuelven una tercera clase de procedencia bajo las zonas de confianza; `self_evolution.mode` (off → propose → auto) conservando siempre el último release firmado como respaldo — el paradigma completo de autoevolución de agentes |

---

## 🔭 Visión

Creemos que la AGI no vivirá únicamente como un cerebro monolítico en un centro de datos en la nube, sino en la colaboración entre los nodos y dispositivos que pertenecen a cada persona. Hoy OpenPanda se centra en hacer fiable ese ciclo local de ejecución y verificación en las máquinas que ya administran los desarrolladores. Las redes intermitentes y de espacio profundo (DTN) ilustran el mismo problema en su extremo: nodos heterogéneos con enlaces que van y vienen. Es una visión a largo plazo, no un despliegue compatible ni una prueba en órbita.

---

## 📚 Documentación

La documentación vive en [`docs/`](docs/README.md): [estado del proyecto](docs/status.md) (qué está verificado y qué solo compilado), la [guía de instalación](docs/install.md), el [FAQ](docs/faq.md), la referencia del [protocolo del bus](docs/protocol.md) y la [guía de ejecución de agentes](docs/agent-execution.md) (selección de modelos, concurrencia y recarga en caliente). Instalación, FAQ, estado y protocolo tienen edición en inglés; la guía de ejecución está en los cinco idiomas. El repositorio incluye además los textos de políticas y legales, la nota de licencias, las notas de trabajo para agentes de IA (`CLAUDE.md` / `AGENTS.md`); los borradores de diseño históricos y los registros de pruebas se mantienen fuera.

---

## 🤝 Contribuir

¡Agradecemos las contribuciones de la comunidad! Consulta [CONTRIBUTING.es.md](CONTRIBUTING.es.md), [SECURITY.es.md](SECURITY.es.md) (el texto canónico es el [SECURITY.md](SECURITY.md) en chino) y [CODE_OF_CONDUCT.es.md](CODE_OF_CONDUCT.es.md) antes de enviar un Pull Request, y ejecuta `make gate` en local. Las contribuciones no triviales requieren asentir al [CLA](CLA.es.md); las correcciones menores y los cambios en `adapters/` están exentos.

---

## 📄 Licencia

OpenPanda se distribuye bajo doble licencia:

- **Comunitaria** — [GNU Affero General Public License v3.0 o posterior](LICENSE) (AGPL-3.0-or-later)
- **Comercial** — licencia propietaria para integración en código cerrado u oferta alojada; consulta [COMMERCIAL.es.md](COMMERCIAL.es.md)

Las versiones publicadas antes del cambio siguen disponibles bajo la licencia MIT.

El uso de OpenPanda está sujeto a los [Términos de uso y exención de responsabilidad](TERMS.es.md) ([en inglés](TERMS.md)).
