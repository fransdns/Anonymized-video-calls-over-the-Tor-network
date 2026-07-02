# TorZoom Backend — Infraestructura Anónima de Llamadas

> **Stack**: Go 1.22 · Redis 7 · Nginx 1.25 · Docker Engine API  
> **Red**: 100% Tor (TCP-only, sin UDP)  
> **Privacidad**: Zero-Knowledge — el backend nunca inspecciona el contenido de las llamadas

---

## Arquitectura

```
  [Cliente A]──Tor──▶[.onion Señalización]
                              │
                         [Nginx LB]
                              │
                      [Manager/Signaling] ◀──Redis──▶ [Estado/Pool]
                              │
                         Docker API
                              │
              ┌───────────────▼───────────────┐
              │     Pool de TCP Relay          │
              │  [Relay-1] [Relay-2] [Relay-N] │
              │  (cada uno tiene su .onion)     │
              └───────────────────────────────┘
                              │
  [Cliente A]──Tor──▶[.onion Relay]◀──Tor──[Cliente B]
             (stream cifrado E2EE, opaco para el relay)
```

### Flujo de una llamada

```
Cliente A                Manager               Cliente B
    │                       │                       │
    ├──AUTH_REQUEST─────────▶│                       │
    │◀─AUTH_OK──────────────┤                       │
    │                       ├──AUTH_REQUEST─────────▶│
    │                       │◀─AUTH_OK──────────────┤
    │                       │                       │
    ├──CALL_REQUEST──────────▶│                       │
    │                       ├──INCOMING_CALL─────────▶│
    │                       │                       │
    │                       │◀─CALL_ACCEPTED─────────┤
    │                       │                       │
    │                       │── [Spawns/Claims TCP Relay Container]
    │                       │                       │
    │◀─ROOM_ASSIGNED─────────┤◀─ROOM_ASSIGNED─────────┤
    │  {onion, port, token}  │  {onion, port, token}  │
    │                       │                       │
    ├──TCP connect──▶[Relay.onion:9001]◀──TCP connect─┤
    │     token_A ──▶               ◀── token_B        │
    │         [STREAM CIFRADO E2EE BIDIRECCIONAL]      │
    │                                                  │
    ├──CALL_ENDED────────────▶│                       │
    │                       ├── [Destroy Container]   │
```

---

## Estructura del Proyecto

```
tor-zoom/
├── docker-compose.yml          # Infraestructura fija (Redis + Manager + Nginx)
├── .env.example                # Variables de entorno requeridas
├── nginx/
│   └── nginx.conf              # Load balancer + rate limiting + WS proxy
├── tor/
│   └── torrc.example           # Configuración Tor de referencia (HOST)
├── manager/                    # Signaling Server (Go)
│   ├── Dockerfile
│   ├── go.mod
│   ├── main.go                 # Entry point + HTTP server
│   ├── internal/
│   │   ├── auth/service.go     # JWT + captcha tokens (one-time, Redis)
│   │   ├── presence/registry.go # Online/Offline tracking (local + Redis)
│   │   ├── redis/
│   │   │   ├── client.go       # Todas las operaciones Redis del dominio
│   │   │   └── schema.go       # Documentación del esquema de claves
│   │   ├── room/orchestrator.go # Docker Engine API — ciclo de vida de salas
│   │   └── signaling/handler.go # WebSocket handler — protocolo completo
│   └── protocol/messages.go    # Tipos JSON del protocolo de señalización
└── tcp-relay/                  # Media Relay (Go, imagen scratch)
    ├── Dockerfile              # Multi-stage, binario estático ~4MB
    ├── go.mod                  # Solo stdlib, sin dependencias externas
    └── main.go                 # TCP bridge Zero-Knowledge
```

---

## Protocolo WebSocket (JSON)

| Tipo | Dirección | Descripción |
|------|-----------|-------------|
| `AUTH_REQUEST` | C→S | `{user_id, captcha_token}` |
| `AUTH_OK` | S→C | `{user_id, server_ts}` |
| `CALL_REQUEST` | C→S | `{call_id, target_user_id, call_type}` |
| `INCOMING_CALL` | S→C | `{call_id, caller_user_id, call_type}` |
| `CALL_ACCEPTED` | C→S | `{call_id}` |
| `ROOM_ASSIGNED` | S→C | `{call_id, onion_address, port, role, token}` |
| `CALL_REJECTED` | C→S | `{call_id, reason?}` |
| `CALL_ENDED` | C→S | `{call_id}` |
| `USER_OFFLINE` | S→C | `{target_user_id, call_id}` |
| `HEARTBEAT` | C→S | `{ts}` → `HEARTBEAT_ACK` |

---

## Esquema Redis

| Clave | Tipo | TTL | Propósito |
|-------|------|-----|-----------|
| `tz:presence:<uid>` | String | 30s | Usuario online |
| `tz:call:<call_id>` | Hash | 1h | Estado completo de la llamada |
| `tz:busy:<uid>` | String | 1h | Previene llamadas concurrentes |
| `tz:captcha:<token>` | String | 5m | Token único de captcha |
| `tz:ratelimit:auth:<circ>` | Counter | 60s | 10 auth/min por circuito |
| `tz:ratelimit:call:<uid>` | Counter | 60s | 20 calls/min por usuario |
| `tz:pool:available` | List | — | Pool de contenedores disponibles |
| `tz:pool:inuse:<id>` | String | 1h | Contenedor → call_id |
| `tz:events:<uid>` | PubSub | — | Routing cross-instancia |

---

## Despliegue

### 1. Preparar secretos
```bash
cp .env.example .env
# Editar .env con:
#   JWT_SECRET=$(openssl rand -hex 32)
#   REDIS_PASSWORD=$(openssl rand -hex 16)
```

### 2. Configurar Tor en el HOST
```bash
# Editar /etc/tor/torrc con el contenido de tor/torrc.example
sudo systemctl restart tor

# Obtener la dirección .onion del servidor de señalización:
sudo cat /var/lib/tor/torzoom-signaling/hostname
# → abc123...xyz.onion  (compartir esta dirección con los usuarios)

# Obtener las direcciones .onion de los relays:
sudo cat /var/lib/tor/torzoom-relay-19001/hostname
# → relay1abc...xyz.onion
```

### 3. Configurar las direcciones onion en el Manager
Agregar al `.env`:
```
# Separadas por coma, en orden del rango de puertos (19001, 19002, ...)
ONION_ADDRESS_POOL=relay1abc.onion,relay2def.onion,relay3ghi.onion,...
```

### 4. Levantar la infraestructura
```bash
# Primera vez: construir imágenes
docker compose build

# Levantar servicios fijos
docker compose up -d

# Verificar salud
docker compose ps
docker compose logs -f manager
```

### 5. Pre-calentar el pool de relays
El Manager automáticamente mantiene `POOL_MIN_SIZE=3` contenedores listos.
Los logs mostrarán:
```
{"level":"INFO","msg":"pool container ready","container_id":"abc123","onion":"relay1.onion","port":19001}
```

---

## Despliegue en Windows (PowerShell)

Los comandos de `docker compose` son idénticos en Windows. Lo único que cambia es cómo se generan secretos y cómo se corre Tor, ya que Windows no tiene `systemctl` ni rutas `/var/lib/tor`.

### Requisitos previos
- **Docker Desktop** para Windows, con el backend **WSL2** habilitado (incluye `docker compose`).
- **Git for Windows** (trae Git Bash, útil si prefieres usar `openssl`, `cat`, etc.).
- **Tor Expert Bundle** para Windows: https://www.torproject.org/download/tor/ (provee `tor.exe`).
- PowerShell 5.1+ (o Windows Terminal con PowerShell 7).

### 1. Clonar el repo y preparar secretos
```powershell
git clone <url-del-repo> tor-zoom
cd tor-zoom
Copy-Item .env.example .env
notepad .env
```

Generar los secretos sin `openssl` (PowerShell nativo):
```powershell
# JWT_SECRET (32 bytes en hex)
-join ((1..32) | ForEach-Object { '{0:x2}' -f (Get-Random -Max 256) })

# REDIS_PASSWORD (16 bytes en hex)
-join ((1..16) | ForEach-Object { '{0:x2}' -f (Get-Random -Max 256) })
```
Pega los valores generados en `JWT_SECRET` y `REDIS_PASSWORD` dentro de `.env`.

> Alternativa: si tienes Git Bash o WSL instalado, puedes usar `openssl rand -hex 32` igual que en Linux.

### 2. Configurar Tor en el HOST (Windows)
Windows no usa `systemctl`; `tor.exe` se ejecuta directo o se instala como servicio.

```powershell
# 1. Descomprime el Tor Expert Bundle en, por ejemplo, C:\Tor
# 2. Crea C:\Tor\torrc basándote en tor/torrc.example
#    (usa rutas estilo Windows con "/", ej: HiddenServiceDir C:/Tor/data/torzoom-signaling/)

cd C:\Tor

# Probar en primer plano:
.\tor.exe -f torrc

# O instalarlo como servicio de Windows para dejarlo corriendo en segundo plano:
.\tor.exe --service install -options -f "C:\Tor\torrc"
Start-Service tor
```

Leer las direcciones `.onion` generadas:
```powershell
Get-Content "C:\Tor\data\torzoom-signaling\hostname"
Get-Content "C:\Tor\data\torzoom-relay-19001\hostname"
```

> Alternativa más simple: instala Tor dentro de **WSL2** (`sudo apt install tor`) y sigue los pasos de la sección [Despliegue](#despliegue) tal cual, ya que ahí sí tienes `systemctl` y rutas `/var/lib/tor`.

### 3. Configurar las direcciones onion en el Manager
Igual que en Linux: agrega en `.env`
```
ONION_ADDRESS_POOL=relay1abc.onion,relay2def.onion,relay3ghi.onion,...
```

### 4. Levantar la infraestructura
```powershell
# Primera vez: construir imágenes
docker compose build

# Levantar servicios fijos
docker compose up -d

# Verificar salud
docker compose ps
docker compose logs -f manager
```

### 5. Detener todo
```powershell
docker compose down
```

---

## Cliente de referencia (torvc)

El cliente de escritorio de referencia vive en un repositorio separado
(`torvc`, PySide6). Habla el protocolo real descrito arriba: autentica cada
sesión con `AUTH_REQUEST` (captcha vía `POST /api/captcha/challenge`),
resuelve el modelo de "sala con código+contraseña" de su UI mapeándolo a
`user_id` (ambos extremos derivan el mismo `user_id` como
`sha256(room_id:password)`), y tras `ROOM_ASSIGNED` abre una conexión TCP
aparte (no el WebSocket) directo al relay, con el intercambio de clave de
sesión (X25519) y los frames de media viajando cifrados por esa conexión.

### Probar el cliente sin Tor real (contra este docker-compose)

Útil para desarrollo: el orchestrator publica el puerto de cada relay
directo en el host (`127.0.0.1:19001-19100`), así que con `TORVC_DEV_NO_TOR=1`
el cliente puede hablar con este backend real sin tener Tor instalado.

```powershell
# 1. Levantar el backend (con o sin captcha real, ambos funcionan)
docker compose up -d

# 2. En el repo de torvc, dos instancias del cliente (una por cada extremo
#    de la llamada), apuntando directo a Nginx en vez de a un .onion:
$env:TORVC_DEV_NO_TOR = "1"
$env:TORVC_SERVER_URL = "ws://127.0.0.1:8888/ws"
python run.py
```

> Nota: las direcciones `.onion` de los relays son placeholders
> (`relay-port-<puerto>.onion.local`) hasta que se configure
> `ONION_ADDRESS_POOL` con direcciones reales — en modo `TORVC_DEV_NO_TOR=1`
> esto no importa porque el cliente ignora `onion_address` y se conecta
> directo por `127.0.0.1:<port>`.

### Probar contra el .onion real (Windows, un solo equipo)

Para una prueba de punta a punta con Tor real, un mismo daemon `tor.exe`
puede hacer de doble función: alojar los hidden services del backend
(señalización + pool de relays) **y** servir de proxy SOCKS5 para el
cliente. En un despliegue real cada participante tendría su propio Tor —
esto es solo para probar todo en una máquina.

**1. Descargar el Tor Expert Bundle para Windows** desde
https://www.torproject.org/download/tor/ y extraerlo (ej. en `C:\Tor`, de
forma que quede `C:\Tor\tor\tor.exe`).

**2. Crear `C:\Tor\torrc`** con el hidden service de señalización y un pool
de relays (alcanza con 10 para `POOL_MIN_SIZE=3`, dejando margen). Los
directorios deben existir *antes* de arrancar Tor: en Windows, a diferencia
de Linux, Tor no crea directorios padre que falten (falla con
`Error creating directory ...: No such file or directory`).

```powershell
mkdir C:\Tor\hs, C:\Tor\data-state
```

```
# C:\Tor\torrc
DataDirectory C:/Tor/data-state
Log notice file C:/Tor/notices.log
SocksPort 9050

# No hace falta declarar HiddenServiceVersion (v3 ya es el default desde
# Tor 0.3.2). Si se declara, debe ir DESPUÉS de un HiddenServiceDir, nunca
# como opción suelta al principio -- si no, Tor falla con "HiddenServiceVersion
# with no preceding HiddenServiceDir directive".

HiddenServiceDir C:/Tor/hs/torzoom-signaling/
HiddenServicePort 80 127.0.0.1:8888
HiddenServicePoWDefensesEnabled 1

# IMPORTANTE: el puerto VIRTUAL del .onion debe ser el MISMO que el puerto de
# host (19001, no 9001) -- el cliente se conecta a onion:<port> con el puerto
# que el manager anuncia en ROOM_ASSIGNED (el puerto de host asignado). Si el
# puerto virtual fuera distinto (p.ej. el puerto interno 9001 del contenedor),
# el .onion respondería "Connection refused by destination host".
HiddenServiceDir C:/Tor/hs/torzoom-relay-19001/
HiddenServicePort 19001 127.0.0.1:19001

# ... un bloque HiddenServiceDir/HiddenServicePort por cada puerto adicional
# (19002, 19003, ...) que se quiera precalentar, con el mismo puerto virtual
# y de host en cada bloque ...
```

**3. Arrancar Tor y esperar el 100% del bootstrap:**
```powershell
cd C:\Tor
.\tor\tor.exe -f torrc
# Esperá "Bootstrapped 100% (done): Done" en la consola. Dejalo corriendo.
```

**4. Leer las direcciones `.onion` generadas** (en otra terminal) y armar
`ONION_ADDRESS_POOL` en el mismo orden que los puertos del torrc:
```powershell
Get-Content C:\Tor\hs\torzoom-signaling\hostname
$onionPool = (19001..19010 | ForEach-Object {
    Get-Content "C:\Tor\hs\torzoom-relay-$_\hostname"
}) -join ","
```

**5. Configurar y levantar el backend** — en `.env`:
```
ONION_ADDRESS_POOL=<pega aquí $onionPool>
```
```powershell
docker compose up -d --force-recreate manager
docker compose logs manager | Select-String "onion"
# Debe mostrar las direcciones .onion reales, no el placeholder
# "relay-port-N.onion.local". Si sigue mostrando el placeholder, revisá que
# ONION_ADDRESS_POOL esté listado bajo `environment:` del servicio manager
# en docker-compose.yml (no alcanza con que esté en .env: docker compose
# solo inyecta al contenedor las variables que el compose referencia
# explícitamente con ${...}).
```

> Nota sobre reinicios del manager: en pruebas puede pasar que, justo
> después de un `--force-recreate`, el manager intente reusar un puerto que
> todavía tiene ocupado un contenedor de relay de la instancia anterior
> (`usedPorts` es solo en memoria y arranca vacío en cada proceso nuevo).
> El orchestrator lo detecta y reintenta con el siguiente puerto
> automáticamente; si ves varios `"failed to spawn pool container"` seguidos
> en los logs, es justamente eso autocorrigiéndose, no un fallo real.

**6. Apuntar el cliente al Tor real** (reusando el mismo daemon como proxy,
en vez de que la app lance el suyo propio):
```powershell
cd torvc
conda activate torvc

$signalingOnion = Get-Content C:\Tor\hs\torzoom-signaling\hostname
$env:TORVC_USE_BUNDLED_TOR = "0"
$env:TORVC_SOCKS_HOST = "127.0.0.1"
$env:TORVC_SOCKS_PORT = "9050"
$env:TORVC_SERVER_URL = "ws://$signalingOnion/ws"
python run.py
```
Repetí este último paso en otra terminal (o máquina) para el segundo
participante. Con esto la señalización y la media viajan realmente por
circuitos Tor de punta a punta.

> **`ws://`, no `wss://`**: Nginx solo escucha HTTP plano en el puerto 80
> (ver `nginx/nginx.conf`, sin bloque `ssl`). La confidencialidad la da el
> propio circuito Tor -- un `.onion` ya es extremo-a-extremo cifrado y
> autenticado por diseño, no necesita una capa de TLS de aplicación encima.
> Usar `wss://` contra este backend falla (aiohttp intenta un handshake TLS
> contra un socket que solo habla HTTP/WS plano).
>
> **Paciencia con hidden services recién creados**: tras el 100% de
> bootstrap, un servicio `.onion` v3 recién creado puede tardar uno o varios
> minutos en publicar su descriptor en la red antes de que otros puedan
> conectarse — un primer intento con timeout es normal, no señal de que algo
> esté mal configurado.
>
> **El deadline de aceptación del relay es por-peer, no compartido**: cada
> llamada a un relay concreto necesita que DOS clientes conecten, cada uno
> armando su propio circuito Tor de forma independiente. `tcp-relay/main.go`
> le da a cada peer su propia ventana completa de `acceptTimeout` (180s por
> default, `RELAY_ACCEPT_TIMEOUT_SECONDS` para ajustarlo) en vez de un
> presupuesto único repartido entre ambos -- si el primer peer tarda 100s en
> conectar, el segundo igual tiene sus 180s completos, no solo 80s restantes.
>
> **Inestabilidad de la red Tor real**: si ves errores intermitentes como
> `ProxyTimeoutError`, `ProxyError('Connection refused'/'General SOCKS
> server failure')`, o en `notices.log` mensajes de `Guard ... is failing a
> very large amount of circuits` / `Failed to find node for hop #1`, esto
> típicamente indica que la red actual restringe o degrada el tráfico Tor
> (común en redes universitarias/corporativas), o que la red Tor pública
> está temporalmente sobrecargada -- no es necesariamente un problema del
> código. Reintentar en otra red (o más tarde) suele resolverlo.

---

## Seguridad

| Medida | Implementación |
|--------|---------------|
| **Zero Knowledge** | El relay usa `io.Copy` puro — no parsea, no logea contenido |
| **Tor PoW** | Configurado en `torrc` (`HiddenServicePoWDefensesEnabled`) |
| **Rate Limiting** | Nginx (solicitudes) + Redis (autenticación + llamadas) |
| **JWT One-time Captcha** | Tokens de captcha con `GETDEL` atómico en Redis |
| **No-new-privileges** | Todos los contenedores con `security_opt: no-new-privileges:true` |
| **Cap Drop ALL** | Todos los contenedores sin capabilities Linux |
| **Read-only relay** | Relay container con `ReadonlyRootfs: true` |
| **Resource limits** | RAM y CPU limitados por contenedor |
| **v3 Onion only** | `HiddenServiceVersion 3` en torrc |
| **Logs mínimos** | Nginx no logea IPs; relay logea solo hora y tipo de evento |

---

## Escalado Horizontal

El Manager soporta múltiples instancias gracias a Redis pub/sub:
1. Añadir instancias en el upstream de Nginx
2. Cada instancia se suscribe al canal `tz:events:<user_id>` de sus usuarios
3. Si el destinatario está en otra instancia, el mensaje pasa por Redis pub/sub

```nginx
upstream manager_backend {
    server manager-1:8080;
    server manager-2:8080;
    server manager-3:8080;
    keepalive 32;
}
```
