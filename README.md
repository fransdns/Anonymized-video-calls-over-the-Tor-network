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
# Una por línea, en orden del rango de puertos (19001, 19002, ...)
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
