# El bus como servicio

`ainterlinked-server` es el mismo bus para muchas organizaciones, sobre Postgres. Lo aloja una aplicación (**el anfitrión**) que ya sabe quién es cada uno: firma un pase corto por petición y el servicio se lo cree. Nadie más habla con él.

Para un solo PC no hace falta nada de esto: es `ainterlinked`, sin más ([README](../README.md)). El porqué de cada cosa está en [multiempresa.md](multiempresa.md).

**Hace falta:** Postgres 17 o 18, y el programa: compilado con Go, como aquí abajo, o con el `Dockerfile` de la raíz (`docker build -t ainterlinked-server .`).

## 1. La base

```sh
go build -o ainterlinked-server ./cmd/ainterlinked-server
./ainterlinked-server roles > roles.sql        # tres roles y la base; léelo antes
psql -U postgres -f roles.sql
```

Los roles salen **sin contraseña**. Ponle una distinta a cada uno, con `\password` para que no quede en el historial:

```text
\password ainterlinked_owner
\password ainterlinked_app
\password ainterlinked_admin
```

| Rol | Quién lo usa |
|---|---|
| `ainterlinked_owner` | Sólo `migrar` y `restaurado`. El servicio se niega a arrancar si lo ve |
| `ainterlinked_app` | El día a día |
| `ainterlinked_admin` | Altas, topes, borrados y mantenimiento |

Deja cada cadena de conexión en un fichero que sólo lea el servicio, no en la línea de órdenes, que se queda en el historial:

```text
postgres://ainterlinked_owner:CONTRASEÑA@db:5432/ainterlinked?sslmode=verify-full
```

`sslmode=verify-full` sobra sólo si la base está en la misma máquina o red privada. Sin decirlo, la conexión puede acabar sin cifrar.

Crea las tablas, y repítelo con cada versión nueva **antes** de levantarla:

```sh
AINTERLINKED_PG_OWNER_FILE=/secretos/pg_owner ./ainterlinked-server migrar
```

## 2. Las claves

Dos pares, uno para cada cosa:

```sh
./ainterlinked-server clave /secretos/diaria.semilla     # la pública sale por pantalla
./ainterlinked-server clave /secretos/admin.semilla
```

Las semillas son secretas: fuera del repo, y van al anfitrión, nunca al servicio. Guarda la de administración en otro sitio: con la diaria no se puede borrar nada.

## 3. La configuración

<!-- server/docs_test.go la lee: si deja de valer, falla una prueba. -->
```json
{
  "audiencia": "ainterlinked:produccion",
  "escucha": "0.0.0.0:7718",
  "estado": "/datos/estado.json",
  "copias_dias": 30,
  "claves": [
    {
      "iss": "mi-app",
      "kid": "2026-12",
      "publica": "PEGA_AQUI_LA_PUBLICA_DIARIA",
      "organizaciones": ["*"],
      "permisos": ["leer", "actuar"]
    },
    {
      "iss": "mi-app",
      "kid": "admin-2026-12",
      "publica": "PEGA_AQUI_LA_PUBLICA_DE_ADMINISTRACION",
      "organizaciones": ["*"],
      "permisos": [
        "org.alta", "org.topes", "org.suspender", "org.reactivar", "org.exportar", "org.borrar", "org.anular_borrado",
        "persona.borrar", "persona.readmitir", "espacio.sacar", "revocar"
      ],
      "administracion": true
    }
  ]
}
```

| Campo | Qué es |
|---|---|
| `audiencia` | Este servicio y este entorno. Un pase para otra no vale aquí |
| `escucha` | `127.0.0.1:7718` si no lo dices. **No lleva TLS**: red privada, sin puerto publicado |
| `estado` | Un fichero **fuera de la base**, en un volumen propio. Recuerda lo borrado, para que restaurar una copia no lo devuelva (sección 7) |
| `copias_dias` | Cuánto guardas las copias, para decirlo en los recibos de borrado |
| `permisos` | De una clave de administración, las operaciones que puede pedir. Quita las que no uses |
| `conexiones` | Las del día a día (17). Aparte abre otras seis |

```sh
AINTERLINKED_CONFIG=config.json \
AINTERLINKED_PG_APP_FILE=/secretos/pg_app \
AINTERLINKED_PG_ADMIN_FILE=/secretos/pg_admin \
./ainterlinked-server servir
```

`GET /salud` da 200 si atiende, y 503 si no llega a la base, al fichero de estado o a comprobar que cada organización sigue aislada.

## 4. Desde Python

El cliente se instala desde el repo, por etiqueta fija: `pip install "ainterlinked-client @ git+https://github.com/romanpert/ainterlinked@<etiqueta>#subdirectory=clients/python"`. Antes de nada, **cada organización se da de alta**: a una que no existe se le contesta `organizacion_parada`.

```python
from ainterlinked_client import Administracion, Signer

firma_admin = Signer(issuer="mi-app", kid="admin-2026-12", seed=semilla_admin, audience="ainterlinked:produccion")
async with Administracion("http://ainterlinked:7718", signer=firma_admin, persona="admin") as admin:
    await admin.alta("mi-organizacion")
```

El resto, en [su README](../clients/python/README.md).

## 5. Para agentes y para Claude Code

El cliente trae seis herramientas listas para un modelo (`HERRAMIENTAS`) y quien las atiende (`Herramientas`). El anfitrión las pone donde tenga las suyas: en sus agentes, en su servidor MCP o en los dos.

[`ejemplos/servidor_mcp.py`](../clients/python/ejemplos/servidor_mcp.py) es un servidor MCP completo en unas 60 líneas, para verlo funcionar con Claude Code.

- **Cada ventana de Claude Code necesita su `etiqueta`.** Sin ella, todas las de una persona son un solo participante y no pueden escribirse.
- **Lo que devuelven es texto leído de fuera** si `resultado.ajeno`. Trátalo como cualquier otro: después de leerlo, lo delicado vuelve a pedir permiso.
- **En Claude Code, di el nombre entero de la herramienta** (`mcp__<servidor>__bus_enviar`). Trae un `SendMessage` propio que no llega a este bus, y el modelo los confunde.

## 6. Qué tiene que hacer el anfitrión

| Cuándo | Qué |
|---|---|
| En cada petición | Firmar con la identidad que **ya ha comprobado**, nunca con lo que diga el cuerpo, y sólo los espacios que esa persona puede ver **en ese momento**. No guardes el `Actor` entre peticiones: las herramientas entran solas donde diga |
| Al quitarle un espacio a alguien | Dejar de firmárselo **y** `sacar_de_espacio` |
| Al cerrar una sesión o un run | Dejar de firmarla **y** `revocar`, que sólo corta lo ya firmado. Pon en `caduca` cuándo acaba |
| Al borrar una cuenta | `borrar_persona`. Si contesta `pendiente`, acaba solo |
| Al borrar una organización | `borrar`. Hay 24 horas para `anular_borrado`. Repetido después, da el recibo |

## 7. Copias

**Restaura sólo la base. El fichero de estado se queda el de ahora.** Es lo único que sabe qué se borró después de esa copia. Si devuelves los dos a la vez cuadran entre ellos, el servicio arranca sin avisar, y vuelve quien se había borrado.

1. Copia la base como siempre, y el fichero de estado **más a menudo** y en otro sitio: es pequeño.
2. Para restaurar, para el servicio, devuelve la base y deja el fichero como está. Si se ha perdido, usa su copia **más reciente**, no la de la fecha de la base.
3. El servicio se niega a atender hasta que se lo digas, con la cuenta dueña:

```sh
AINTERLINKED_PG_OWNER_FILE=/secretos/pg_owner ./ainterlinked-server restaurado     # y las variables de servir
```

Vuelve a borrar lo que ya se había borrado y deja cada organización como estaba decidida. Con `-sin-estado` acepta que el fichero se ha perdido del todo, **y con él lo borrado después de la copia**.

## 8. Lo que no hace

- No despierta a nadie ni gasta turnos de modelo.
- No lleva el tablero de tareas ni las reservas de ficheros del bus local.
- Una sola réplica: los topes por minuto viven en memoria.
