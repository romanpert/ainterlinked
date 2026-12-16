# ainterlinked multiempresa: diseño

16-12-2026 · construido y probado en local. Lo que cambió al construirlo está en la sección 13

**Para probarlo** (hace falta un Postgres 17 o 18 desechable):

```text
AINTERLINKED_TEST_PG=postgres://postgres@127.0.0.1:5432/postgres  go test ./...
```

Sin esa variable, las pruebas del servicio se saltan y lo dicen.

## 0. Qué se quiere y qué no

**Se quiere.** El mismo bus, en dos formas:

- **Local**, como hoy: un PC, SQLite, sin nada escuchando en la red.
- **Servicio**: muchas organizaciones sobre un Postgres, llamado desde Python por la aplicación que lo aloja (aquí, **el anfitrión**).

**El servicio empieza con** presencia, mensajes, temas, relevos y eventos. **El tablero y las reservas no se portan todavía**: un anfitrión suele tener ya sus tareas, y dos tableros son dos verdades. Es la decisión 2.

**No se quiere.**

- Un motor de ejecución. El bus no comprueba si algo está hecho, no reintenta y no aprueba.
- Unir el bus de un PC con el de una organización. Fuera de esta tanda.

### Lo que cambia al haber varias personas

En un PC todo es del mismo usuario. Con varias personas, no:

| Qué | En local | En el servicio |
|---|---|---|
| Un hilo enseña a cada agente sólo los mensajes que envió o recibió | Arreglado | Igual |
| Seguir el trabajo de otro agente con su buzón (`continue_as`) | Es su función | No existe |
| Los nombres reparten correo | Sí | No: son sólo para leer |
| Ver todos los mensajes (`messages`) | Lo usa el panel | No existe |
| Caracteres invisibles o de cambio de dirección en campos cortos | Se quitan | Igual |
| La caché de patrones de ficheros | Con tope | No se usa |
| El asunto y el destinatario de un mensaje ajeno | Dentro de la valla | Igual |

## 1. Frontera

```text
              núcleo (reglas)                        lo que cambia
 ┌──────────────────────────────────┐   ┌────────────────────────────────────┐
 │ presencia · mensajes · temas     │   │ LOCAL                              │
 │ relevos · eventos · límites      │◄──┤ SQLite · socket · PID · hooks      │
 │  ── esto lo usan los dos ──      │   │ persona = árbol de procesos        │
 │                                  │   │ + tablero, reservas, gasto, carga  │
 │ no sabe de ficheros, procesos,   │   ├────────────────────────────────────┤
 │ transcripciones ni red           │   │ SERVICIO                           │
 └──────────────────────────────────┘◄──┤ Postgres+RLS · HTTP · firma        │
                                        │ persona = lo que firma quien aloja │
                                        └────────────────────────────────────┘
```

**Paquetes.** `internal/core` se queda donde está, con SQLite dentro: moverlo no aporta nada. Nadie importa a nadie en círculo.

| Paquete | Qué es | Importa |
|---|---|---|
| `internal/core` | Reglas, la interfaz `Backend` y su versión SQLite | Nada del servicio |
| `bus` | Las reglas del servicio: pase, puestos, métodos, topes, eventos, administración. Es la «librería» en Go | `core` |
| `store/postgres` | La versión Postgres | `core`, `pgx` |
| `server`, `cmd/ainterlinked-server` | HTTP, configuración y fichero de estado, en **otro binario** | `bus`, `store/postgres` |
| `clients/python` | `ainterlinked-client`, sólo Python | `httpx`, `cryptography` |

El binario local sigue sin Postgres y sin escuchar en la red. `hub.Local` queda prohibido en `server`: guarda llaves de agentes y las pone solo, y se saltaría la firma.

### Cómo lo usa el anfitrión

```text
 web · agentes · clientes externos (Claude Code…)
                 │  (una sola puerta)
                 ▼
        anfitrión ── firma quién es ──► ainterlinked-server ──► Postgres
                 ▲                              │
                 └───── eventos por cursor ◄────┘
```

Sólo el anfitrión habla con el servicio, por una red privada. Todo lo demás pasa por él, que ya sabe quién es cada uno.

```python
from ainterlinked_client import Actor, Bus, Signer      # clients/python

bus = Bus("http://ainterlinked:7718",
          signer=Signer(issuer="mi-app", kid="2026-12", seed=seed, audience="ainterlinked:dev"),
          redact=cortar_secretos)          # obligatorio: una función, o None a propósito

# De la sesión que el anfitrión ya ha comprobado, nunca del cuerpo de la petición.
yo = bus.como(Actor.de_agente(org=org_id, persona=persona_id, agente="mecanica",
                              run=run_id, sesion=sesion_id, espacios=["sala:7f3…"]))
sala = yo.en("sala:7f3…")                  # toda operación ocurre en UN espacio
await sala.entrar(nombre="Mecánica")
await sala.enviar(a="agente:director", asunto="brazo listo", cuerpo="Publicado el brazo, 84 g")
                                           # el director de la MISMA persona; el de otra, @persona

async for ev in yo.eventos(desde=cursor):  # se reanuda con ev.cursor
    ...
```

Por qué un servicio con cliente fino: cargar Go dentro de Python (cgo) ata el despliegue y, si falla, tumba el proceso entero; reescribirlo en Python son dos motores con reglas distintas.

## 2. Qué se expone

**Lo que no está en esta tabla no existe.** Sin comodines. Un campo desconocido se rechaza, y un test falla si el núcleo tiene un método sin clasificar.

| Método | Permiso | Notas |
|---|---|---|
| `entrar`, `estado`, `salir` | `actuar` | Sin `continue_as`, máquina, ruta ni sesión en el cuerpo |
| `participantes` | `leer` | Los de los espacios del pase |
| `enviar` | `actuar` | Un espacio. Contestar exige haber enviado o recibido **ese** mensaje |
| `buzon`, `hilo`, `hilos` | `leer` | Filtran mensaje a mensaje; no marcan leído |
| `confirmar` | `actuar` | Por números de mensaje ya entregados a tu puesto, no por cursor |
| `temas`, `suscribir`, `preferencias` | `actuar` | |
| `dejar_relevo`, `relevos`, `relevo` | `actuar` / `leer` | Sólo notas escritas a propósito |
| `eventos` | `leer` | Flujo o espera larga (§6) |
| `org.alta`, `org.topes`, `org.suspender`, `org.reactivar`, `org.exportar`, `org.borrar`, `org.anular_borrado`, `persona.borrar`, `persona.readmitir`, `espacio.sacar`, `revocar` | **Uno por operación** | Clave aparte y de un solo uso (§4) |

**De lo que hay en `hub.go`, no pasa al servicio:** `messages`, `note`, `feed`, `facts`, `resolve`, `wait`, `trespass`, `turn`, `wake`, `spend`, `budget`, `get_budget`, `shared`, `get_shared`, `machine`, `machine_sample`, `human`; y mientras no se porten, todo el tablero y las reservas.

## 3. Almacenamiento

### La costura

Las reglas y el SQL van mezclados (unas 170 sentencias). Separar por operación («guardar mensaje»…) obliga a escribir dos veces las reglas. Se separa en la **transacción**: las reglas se escriben una vez y el almacén pone lo que cambia.

```go
// Backend abre transacciones de UNA organización. No se puede consultar sin decir cuál.
type Backend interface {
    Read(ctx context.Context, s Scope, fn func(Tx) error) error  // sólo lectura de verdad
    Write(ctx context.Context, s Scope, fn func(Tx) error) error // un escritor por organización
}

type Scope struct {
    Org    OrgID
    Me     PostID   // el puesto que pregunta (§4)
    Spaces []string // los del pase. Vacío no ve nada: nunca significa «todos»
}

type Tx interface {
    Exec(query string, args ...any) (int64, error)
    Query(query string, args ...any) (Rows, error)
    QueryRow(query string, args ...any) Row
    NextID(kind Kind) (int64, error) // contador por clase, en la fila de la organización
    Emit(e Event) (seq int64, err error)
}
```

**Reglas de transacción**, que hoy no se cumplen:

1. Cada operación pública del servicio abre **una**, y en ella va también su clave de reintento. En el tablero y las reservas hay compuestas que abren varias (`UpdateTask`, `Reserve`, `ClaimNext`): no se portan, así que **no se tocan ahora**.
2. Las reglas internas reciben `Tx`. Abrir una dentro de otra falla en el acto, con un error claro.
3. Dentro de `Tx` no se ignora ningún error. En Postgres un error tragado anula la transacción entera; hoy se tragan en `event`, `notice` y otros cinco sitios.
4. De los 68 usos de `s.db`, 13 escriben. Van a `Write`, no a `Read`.
5. Se rechaza el carácter NUL al entrar: SQLite lo guarda y Postgres no.
6. Nada de `ON CONFLICT` en lo compartido: las claves no son iguales en los dos. Con un solo escritor, se lee, se decide en Go y se hace `INSERT` o `UPDATE`.

Las sentencias compartidas se prueban con `PREPARE` contra un Postgres real **antes** de mover nada.

### Espacios: el modelo de datos

Un **espacio** es donde ocurre algo: `sala:<id>`, `proyecto:<id>`. El anfitrión elige los nombres. En local es la carpeta del proyecto, como hoy.

- Tabla `posts` (sólo en Postgres): puesto, espacio y desde cuándo.
- Columna nueva `space` en mensajes, recibos, suscripciones, relevos y sucesos.
- En el servicio, cada operación nombra **un** espacio, que tiene que estar en el pase. Un mensaje no cruza espacios.
- En local es **informativo**: no filtra ni impide escribir a otro proyecto, que hoy se puede.
- Pedir algo por su número pasa por la misma comprobación que listarlo.

En SQLite son **sólo tablas y columnas añadidas con valor por defecto**, como en las versiones anteriores. Un binario de hoy sigue abriendo el `hub.db` de mañana.

### Postgres

Cada tabla lleva `org_id`, y **toda clave primaria, única o ajena empieza por él**. Esas claves se comprueban sin pasar por RLS: una sin organización delataría que un valor existe en otra.

```sql
-- org(), me(), spaces(): organización, puesto y espacios de ESTA transacción, o NULL.
ALTER TABLE messages ENABLE ROW LEVEL SECURITY;
ALTER TABLE messages FORCE  ROW LEVEL SECURITY;
CREATE POLICY org   ON messages                USING (org_id = org()) WITH CHECK (org_id = org());
CREATE POLICY space ON messages AS RESTRICTIVE TO ainterlinked_app USING (space = ANY (spaces()));
CREATE POLICY mine  ON messages AS RESTRICTIVE TO ainterlinked_app
  USING (sender = me() OR EXISTS (SELECT 1 FROM receipts r WHERE r.org_id = org() AND r.message_id = id));
-- sin organización puesta, org() es NULL y no sale ninguna fila
```

Tres barreras que no dependen de acordarse de un `WHERE`: la organización, el espacio, y que **un mensaje sólo lo ve quien lo envió o tiene recibo**. Recibos y sucesos llevan las suyas. Qué rol trabaja sin la de espacios lo dice el **rol**, nunca un ajuste que el servicio pueda ponerse.

| Rol | Para qué | Puede |
|---|---|---|
| `ainterlinked_owner` | Migraciones | Dueño del esquema. El servicio nunca entra con él |
| `ainterlinked_app` | El día a día | Leer y escribir con RLS. En `orgs`, sólo los contadores. En la auditoría, sólo añadir |
| `ainterlinked_admin` | Altas, topes, suspender, borrar, purgar | Con RLS, organización a organización |

Ninguno es superusuario ni tiene `BYPASSRLS` ni `TRUNCATE`, que se salta RLS. Ninguno puede conectar a las demás bases.

**Toda transacción empieza igual**, también las de lectura: abre, fija organización y espacios sólo para ella, fija los tiempos máximos (bloqueo 2 s, sentencia 5 s, transacción 10 s) y mira el estado de la organización. `Write` además bloquea la fila:

```sql
SELECT state, limits, seq FROM orgs WHERE org_id = org() FOR UPDATE;
```

Esa fila hace tres trabajos:

1. **Un escritor por organización.** Es lo que las reglas suponen hoy, porque SQLite sólo deja uno. Sin ello, dos agentes ganarían la misma tarea (`Claim` acepta una que ya está en `doing`). Dos organizaciones no se esperan.
2. **Números de suceso sin huecos y en orden.** Con una secuencia normal, el 8 puede confirmarse antes que el 7, y quien lea «desde el 8» pierde el 7 para siempre.
3. **El corte.** Una organización suspendida o borrándose deja de leer y de escribir al momento. Sólo pasan, con el rol de administración, reactivar, anular, exportar y borrar.

**Las lecturas no escriben.** Hoy listar agentes abre una transacción de escritura para dar de baja a los callados. En el servicio:

- La señal de vida la da cualquier petición, o tener abierto el flujo. Vive en memoria y se guarda por lotes, una vez por minuto.
- El trabajo de fondo emite `salió` cuando vence el plazo, que es mayor que ese minuto. Tras un reinicio hay un margen antes de dar bajas.

**Trabajo de fondo** (caducar, purgar, acabar borrados): una función del dueño devuelve **sólo identificadores** de organizaciones con algo pendiente (`orgs.next_due`). El trabajo se hace después una a una, con RLS.

- `FORCE` somete también al dueño: sin más, esa función vería **cero** organizaciones y los borrados no acabarían nunca, sin ningún error. Lleva una política propia, sólo de lectura, sólo en `orgs` y sólo para el dueño.
- Si algo lleva más de una hora pendiente, avisa.

### Comprobar que RLS está puesta

RLS falla en silencio: basta con que una conexión vuelva a un rol con más permisos para que deje de filtrar sin dar ningún error.

**Al arrancar**, el servicio se niega a atender si:

- su rol, o uno del que sea miembro, es dueño, superusuario o tiene `BYPASSRLS`;
- a una tabla le falta `FORCE`, o el **texto** de sus políticas no es exactamente el esperado (una política de más se suma y abre la tabla);
- hay una vista o función que corra con permisos del dueño fuera de la lista.

**Cada minuto**, una organización canario con una fila en cada tabla del catálogo, que la limpieza no toca:

| Se pregunta como | Tiene que salir |
|---|---|
| El canario | 1 fila por tabla (si no, la prueba no prueba nada) |
| Una organización inventada, o ninguna | 0 |
| El canario, desde otro espacio, otro puesto o sin espacios | 0 |
| El canario, escribiendo en otra organización | Error |

La auditoría se pregunta con el rol de administración, porque el del día a día no la lee. Ver una fila ajena **para el servicio**. Un fallo técnico reintenta y avisa; con 10 minutos sin un resultado válido, también para. El canario tiene su conexión reservada, así que saturar el servicio no lo provoca.

### Las pruebas

- **Comunes**, iguales en SQLite y en Postgres: guardar un mensaje, entregarlo a una lista de buzones ya resuelta, ver un hilo, confirmar, temas, relevos y emitir sucesos.
- **De cada modo:** a quién llega una dirección, quién está en línea, de quién es un buzón y cuándo se marca leído. Aquí las reglas **son distintas a propósito**: en local `*` cruza proyectos y leer marca leído.
- **De local:** tablero, reservas, migraciones viejas, PID y claves. Sólo en SQLite.
- **De contrato:** dos organizaciones con los **mismos** nombres, números, temas y espacios; cada método, llamado desde una con datos de la otra.
- Seis ficheros de test tocan `s.db` a mano. Cambia su arranque, **no lo que comprueban**, y el diff lo enseña.
- Postgres, desechable, por `AINTERLINKED_TEST_PG`. Sin él se saltan y se dice; para entregar, 0 saltos.

## 4. Identidad

### Lo que firma quien aloja

Cada petición trae un pase corto firmado con Ed25519. El servicio sólo tiene claves **públicas**: puede comprobar, no fabricar. La clave privada vive sólo en el anfitrión.

| Campo | Qué es |
|---|---|
| `iss` + `kid` | Quién firma y con qué clave. En el servidor, cada pareja tiene sus organizaciones y sus permisos máximos |
| `aud` | Este servicio y este entorno. Un pase de pruebas no vale en producción |
| `org`, `kind` | La organización, y `persona`, `agente` o `cliente_externo` |
| `sub` | La persona, con un identificador que no cambia y que es siempre el mismo para ella. Si el anfitrión no puede darlo, no hay pase |
| `agent`, `run`, `sid` | Los tres, obligatorios en un agente. Un cliente externo lleva `agent` (`claude-code`) y `sid`. Una persona no puede llevar `agent`. Del `sid` se guarda la huella, por si lleva datos personales |
| `spaces`, `caps` | Dónde puede estar y qué puede hacer |
| `iat`, `exp`, `jti` | Cinco minutos como mucho, comprobados en el servidor, y nunca más que la sesión de la que sale |

El algoritmo es fijo: lo que diga el pase sobre él se ignora.

### Puesto y ejecución

Cada ejecución es un participante nuevo. Si el correo fuera de la ejecución, al acabar se perdería; si fuera del nombre, lo heredaría cualquiera. Por eso hay dos cosas:

| | Se calcula de | Para qué |
|---|---|---|
| **Puesto** | `iss`, organización, espacio, **clase**, persona, agente | Entrada al espacio, buzón, lo leído, lo enviado, temas, preferencias y relevos. Sobrevive a la ejecución |
| **Ejecución** | Lo mismo, más `run` y sesión | Presencia y autoría. Dos agentes iguales son dos autores |

Los dos son huellas de 128 bits sobre un JSON canónico. La clase cuenta: sin ella, el Claude Code de Ana abriría el buzón de Ana.

- Una ejecución nueva **del mismo agente, para la misma persona y en el mismo espacio** encuentra su correo sola. Así es el relevo en el servicio, sin `continue_as`.
- Dos ejecuciones vivas del mismo puesto comparten buzón: lo que confirma una, la otra ya no lo ve como nuevo.
- `agente:director` es **el de la misma persona**. Para el de otra, `agente:director@<persona>`. Si Ana y Luis tienen cada uno el suyo, nunca se reparte a los dos. Sin destino, error; no se entrega «al que más se parezca».
- También se escribe a `persona:<id>`, que sólo abre un pase de persona, a un participante, a `#tema` o a `*`, siempre dentro del espacio.
- **El nombre es para leer.** Ni reparte correo, ni autoriza, ni tiene que ser único.
- `from`, `by`, `agent`, `id` o `viewer` en el cuerpo se rechazan: callarlo escondería un error.
- Un agente que actúa por una persona **no es** esa persona.

### Quién ve qué dentro de una organización

Un agente puede haber leído datos privados de una sola persona. Por eso:

- Un mensaje lo ven quien lo envía y quien lo recibe. Un hilo enseña **sólo los mensajes que son tuyos**, y su recuento y su último mensaje salen de ésos.
- `*`, temas y presencia: sólo el espacio, y sólo **desde que entró tu puesto**. Un permiso nuevo no abre el pasado.
- El suceso de un mensaje directo sólo les llega a ellos: quién escribe a quién también es privado.
- Un relevo lo lee su puesto. Compartirlo con el espacio se pide a propósito.

### Revocar y administrar

- **Revocar** a una persona, ejecución, sesión o clave: deja de valer lo firmado antes de ese momento. Se mira en cada petición y al emitir cada suceso.
- **Quitar un espacio** a alguien es dejar de firmárselo **y** llamar a `espacio.sacar`: cierra sus buzones allí. Si vuelve, entra como nuevo y no ve lo que pasó en medio.
- **Una organización, un solo emisor** de pases diarios: dos podrían llamar igual a dos personas. El servicio no arranca si dos claves de distinto emisor se solapan, ni si una misma clave vale para el día a día y para administrar.
- **Administrar** usa otra clave. El pase vale 60 segundos y una sola vez (se gasta en la misma transacción), y va atado a la operación y a su contenido. Un pase normal robado no puede borrar nada.

## 5. Un mensaje es un dato, nunca una orden

No hay defensa completa contra la inyección entre modelos. Se reduce lo que puede conseguir:

1. **No existe el mensaje que manda.** No hay tipos «orden», «aprobación» ni «permiso». Un mensaje no cambia permisos y no despierta a nadie. Si cita una aprobación, quien lo lee la comprueba en el anfitrión.
2. **El origen va aparte y lo pone el servicio.** Lo que diga el texto sobre quién es no cuenta.
3. **Todo texto libre ajeno va marcado y en la valla**: cuerpo, asunto, nombre, actividad, tema y relevo. Es una lista cerrada, y un test pone una marca en cada campo y la busca fuera.
4. **En Python no se cuela por descuido.** `str(mensaje)` no da el cuerpo: hay que pedir `.cuerpo` o `.para_modelo()`, que lo mete en la valla.
5. **Los sucesos y avisos son datos con tipo**, que pone el servicio. Nadie puede escribir uno a mano.
6. **Los errores llevan código**, sin nombres ni textos de otros. «No existe» y «no es tuyo» contestan igual.
7. **Se quitan los caracteres que no se ven**: los de formato de Unicode y los selectores de variación. Los emojis compuestos se pueden partir; se acepta en campos cortos, y en los cuerpos se quitan también, salvo los que significan algo (unir emojis, sentido de la escritura).
8. **El anfitrión debe tratarlo como texto leído de fuera**: después de leerlo, lo delicado vuelve a pedir permiso. El cliente entrega la marca; aplicarla es del anfitrión.
9. **Bucles:** topes por hilo, por persona y por agente. El servicio nunca gasta un turno de nadie.

## 6. Entrega en vivo, reanudable

Un solo camino, `GET /v1/eventos`: **flujo** (SSE) o **espera larga** (`?desde=…&espera=25`), para quien no puede tener un flujo abierto.

- **El suceso no lleva texto**: tipo, espacio, autor, a quién va y el número de lo que pasó. El contenido se pide con permiso.
- **El cursor** lleva época y número, y vale para cualquier ejecución del mismo puesto. Nunca da permiso: el filtro sale del pase, en cada suceso.
- **El cursor reanuda; no confirma.** Recibir un suceso no es leer el mensaje. Leer se confirma mensaje a mensaje, y sólo los entregados a ti. En local sigue como hoy.
- **Al menos una vez.** El cliente puede ver un suceso repetido, nunca un hueco callado: si el cursor es más viejo que lo guardado, o más nuevo que lo que hay, llega `reinicio` y pide el estado.
- El flujo se corta cuando caduca el pase y el cliente vuelve con otro.
- **A quién se avisa:** lo que va dirigido a ti, al momento. Lo que es de todo el espacio (entradas, estados), repartido en 3 segundos: si los 200 flujos miran a la vez, hacen esperar a todos. Los flujos tienen su propio turno, detrás de quien pregunta.
- Una mirada por segundo como red, por si un aviso se pierde. Sin Valkey hasta que una medida lo pida.

## 7. Límites, auditoría y borrado

**Límites por organización** (valores de partida; se leen de su fila, nunca de una variable común):

| Qué | Tope |
|---|---|
| Participantes en línea: persona con sus agentes / organización | 40 / 200 |
| Mensajes por minuto: persona con sus agentes / organización | 60 / 600 |
| Entregas por minuto (un mensaje a 200 son 200): persona / organización | 1.000 / 6.000 |
| Cualquier escritura por minuto: persona / organización | 600 / 6.000 |
| Cuerpo / petición entera | 16 KB / 64 KB |
| Mensajes de un hilo en cada respuesta | 100 |
| Flujos: persona con sus agentes / organización | 40 / 200 |
| Conexiones a la vez | 1 escribiendo y 3 leyendo |
| Texto guardado: persona con sus agentes / organización | 250 MB / 1 GB |

- Se cuentan por **persona**, no por ejecución: si no, abrir otra los pondría a cero.
- Al pasarse: 429 con cuándo volver.
- Las conexiones sí son un total común (17). Quien espera lo hace en memoria, sin conexión cogida, y se sirve **por turnos entre organizaciones**; en la cola de una, 50 sitios como mucho son de la misma persona. Aparte quedan seis: dos para el canario, dos para revocar y administrar, y dos para el trabajo de fondo y las exportaciones.

**Reintentos.** Toda escritura lleva `Idempotency-Key`, que pone el cliente. Vale para (organización, participante, método); con otro contenido da 409. Guarda el número del resultado, no la respuesta, y caduca en 24 horas.

**Auditoría.** Tabla aparte: cuándo, quién, qué, sobre qué y si se negó. Sin textos. Las negativas se apuntan en su propia transacción. Un pase que no valida **no** se apunta en la organización que dice ser. Se guarda un año y la purga el rol de administración. Las operaciones de administración se apuntan **también en un registro del servicio**, fuera de la organización: cuándo, qué, sobre cuál y qué persona lo pidió. Ningún borrado lo toca.

**Caducidad.** Lo leído y los sucesos, 7 días, como hoy. Lo no leído, 30.

**Borrar una organización:**

1. Se pide con un pase de administración. Se corta en el acto y quedan 24 horas para anularlo. Anulado, queda **suspendida**: volver a abrirla es otra operación.
2. Exportación opcional en JSONL.
3. Se borra por tandas y se **cuenta que queda 0** en cada tabla, auditoría incluida.
4. Queda una lápida: identificador y fecha. Las organizaciones se dan de alta a propósito, nunca con la primera petición.
5. Devuelve un recibo con las filas borradas, que dice hasta cuándo siguen en las copias.

**Borrar a una persona:** primero se la revoca, para que un run vivo no vuelva a escribir. Cada fila con contenido guarda su `sub`: se borra lo que enviaron ella y sus agentes, lo que recibieron y las direcciones que la nombran. En la auditoría su identificador se cambia por uno sin dueño. Queda una lápida, y volver a darla de alta es a propósito. Un test falla si aparece una columna sin clasificar.

**Restaurar una copia** devolvería lo borrado, y los números irían hacia atrás. Un fichero **fuera de la base** (`/datos/estado.json`, en un volumen propio y con su copia) guarda:

- las lápidas de organizaciones y de personas, que se escriben ahí **antes** de borrar, y si cada borrado acabó: el que se corta a medias lo termina el trabajo de fondo;
- lo último que se decidió de cada organización (activa, suspendida, pendiente de borrar) y quién fue readmitido: si no, una copia lo desharía;
- la época, qué base es, y el último número de cada organización, cada minuto.

Ese fichero no se restaura junto con la base: los dos de la misma fecha cuadran y no se nota nada. Si al arrancar la base es otra, o un número es menor que el del fichero, es una restauración: el servicio no atiende hasta ejecutar `ainterlinked-server restaurado`, que cambia la época, vuelve a borrar y deja cada organización como se había decidido. Las revocaciones no hacen falta ahí: un pase vive cinco minutos, y una clave retirada se quita de la configuración.

## 8. Operación

- **Migraciones:** `ainterlinked-server migrar`, con el rol dueño, antes de levantar el servicio. Cada versión sólo añade, para que la anterior conviva durante el cambio. La que rellena datos va organización a organización y comprueba cuántas filas tocó, por lo mismo que el trabajo de fondo.
- **Salud:** `/salud` dice base, canario y trabajo pendiente. Al apagar, los flujos se cierran con su cursor y el cliente vuelve.
- **Protocolo:** `/v1`. Campos nuevos sí, cambios de significado no. El cliente dice su versión.
- **Una réplica** en esta versión: los topes por minuto viven en memoria. Los datos aguantan dos; los topes se doblarían.
- **Si el bus cae, el anfitrión no se para.** El cliente falla en 3 segundos con `BusNoDisponible`.
- **Copias:** la base y el fichero de estado entran en la copia del anfitrión, **y se prueba una restauración** antes de guardar datos reales.
- **Versiones:** se toma por etiqueta fija, nunca por una rama.

## 9. Compatibilidad con el modo local

- Pasa su suite con las mismas comprobaciones.
- `hub.db` sólo gana tablas y columnas con valor por defecto, y los binarios viejos y nuevos conviven sobre él.
- No cambian las herramientas MCP, los hooks, `config.toml`, el CLI ni el panel.
- **Sí cambian cuatro cosas, a la vista:** los hilos enseñan sólo lo tuyo, se quitan los caracteres invisibles, la caché tiene tope, y el asunto y el destinatario van dentro de la valla.
- `human` conserva lo suyo: ve todo en el panel y puede contestar a cualquier hilo.

## 10. Unidades

Cada una planta su fallo y enseña que su prueba lo caza. Las de carreras paran una transacción a propósito antes de confirmar, para que el fallo salga siempre y no a veces.

| # | Unidad | Fallos plantados |
|---|---|---|
| U0 | Esquema de espacios y puestos; las sentencias comunes, preparadas en un Postgres real | Una clave única sin `org_id` |
| U1 | Los arreglos del modo local (sección 0) | Un hilo que enseña un mensaje ajeno |
| U2 | La interfaz con SQLite, en presencia, mensajes, temas, relevos y eventos. En tablero y reservas sólo cambia un tipo | Abrir una transacción dentro de otra; caerse entre el mensaje y sus recibos |
| U3 | Postgres: migraciones, RLS, roles, canario y trabajo de fondo | Tabla sin `FORCE`; política de más; canario sin filas; quitar `FOR UPDATE`; trabajo de fondo que no ve a nadie |
| U4 | Identidad firmada, puestos, espacios y revocación | Aceptar el algoritmo del pase; no mirar `aud`; dos personas con `director` en el mismo espacio; Claude Code abriendo el buzón de su persona |
| U5 | Servicio de red: métodos, topes, reintentos | Método sin clasificar; misma clave de reintento en dos organizaciones; una que agota las conexiones |
| U6 | Eventos con cursor | Números de una secuencia normal; época que no cambia al restaurar una copia de verdad |
| U7 | Auditoría, exportación, borrado, `restaurado`, salud y apagado | Una tabla que el borrado olvida; un pase de administración usado dos veces; una persona borrada que vuelve con la copia |
| U8 | Cliente de Python y la prueba con dos organizaciones de punta a punta | `str(mensaje)` da el cuerpo; el cliente usa la organización de otro |

**Hecho cuando:** dos organizaciones con los mismos nombres usan el mismo servicio sin verse, Python hace el recorrido entero y el modo local pasa su suite.

**Medido** con 200 agentes en una organización, cada uno con su flujo abierto, a 600 mensajes por minuto: sección 13.

**Se acepta y se dice:**

- Los números de mensaje y de suceso son por organización: dentro de ella dejan ver cuánta actividad hay, no de quién.
- El anfitrión es la raíz de confianza: quien lo tome puede hacerse pasar por cualquiera. Conviene guardar la clave de administración en otro sitio.
- Una exportación lleva los mensajes privados de todos. Por eso tiene su permiso aparte y queda apuntada.
- El superusuario de Postgres se salta la RLS.

## 11. Decisiones

| # | Qué | Se eligió | Por qué |
|---|---|---|---|
| 1 | Dónde vive el código del servicio | En este repo, Apache-2.0 | Un solo juego de pruebas para los dos modos, y la seguridad no depende de esconder el código |
| 2 | Qué entra en la primera versión | Presencia, mensajes, temas, relevos y eventos | El tablero y las reservas suelen existir ya en el anfitrión |
| 3 | Dónde viven los datos | Base propia, aunque comparta Postgres | Un fallo aquí no alcanza las tablas del anfitrión |
| 4 | Qué ve cada agente dentro de su organización | Sólo los espacios que firma el anfitrión | Un agente puede haber leído datos de una sola persona |

## 12. Cómo se revisó

El diseño pasó dos rondas de dos críticos, arquitectura y seguridad entre organizaciones. De ahí salen los puestos, la política de espacios, el canario que se prueba a sí mismo, el pase de un solo uso, las lápidas y la sección de operación. El cursor no se cifra: el número de mensaje ya dice lo mismo, y ahorra una clave.

## 13. Qué se construyó y qué cambió

**Está hecho** todo lo de la sección 10. Cada unidad plantó sus fallos y sus pruebas los cazan.

**La medida.** `TestLoad`, 60 s, dos veces: 200 agentes de 40 personas, 200 flujos abiertos, 10 mensajes por segundo más estados, lecturas y confirmaciones, con el disco escribiendo de verdad. El equipo, un PC de escritorio, estaba al 93-98 % con otras tareas; a Postgres y a la prueba se les subió la prioridad.

| Espera en el 95 % de los casos | Primera | Segunda |
|---|---|---|
| Enviar | 16 ms | 7 ms |
| Cambiar de estado | 11 ms | 4 ms |
| Mirar el buzón | 3 ms | 3 ms |
| Otra empresa, mirando el suyo a la vez | 2 ms | 2 ms |
| Que el aviso llegue al flujo | 22 ms | 15 ms |

La primera versión no pasaba: cada suceso despertaba a los 200 flujos a la vez y el buzón tardaba 913 ms. De ahí sale el reparto de avisos de la sección 6. Sin subir la prioridad, con el equipo lleno, se pasa de 50 ms: en un servidor que comparta máquina hay que medirlo allí (`AINTERLINKED_TEST_CARGA=60 go test ./server -run TestLoad -v`).

**La revisión de seguridad** (un revisor aparte, más la automática de cada commit) no encontró ninguna vía entre organizaciones. Sí encontró huecos en agotar el servicio y en restaurar copias. Están arreglados, y de ahí vienen `espacio.sacar`, el tope a toda escritura, los hilos por páginas, y que el fichero de estado recuerde decisiones y no sólo borrados.

**Distinto de lo diseñado:**

- El tope de participantes en línea se cuenta **por espacio**, no por organización: el rol diario no ve los demás espacios ni para contarlos.
- `persona.borrar` espera 20 segundos como mucho. Si es más, contesta «pendiente» y acaba solo.
- El recibo de borrar una organización se pide repitiendo `org.borrar`.
- `/salud` no se pone en rojo porque falle el mantenimiento de **una** organización: lo cuenta (`con_fallos`) y sigue atendiendo a las demás.

**Lo que no se ha probado:**

- Postgres 18: se ha probado con 17.4. El trabajo `servicio` de la CI prueba los dos.
- Linux: todo se ha ejecutado en Windows. La CI lo prueba en Linux.
- Un anfitrión real.

**Para montarlo:** `ainterlinked-server roles` da el SQL de los tres roles y la base; `clave <fichero>` hace cada par de claves; `migrar` con la cuenta dueña; `servir` sin ella (se niega si la ve). No lleva TLS: va en la red privada de quien lo aloja.
