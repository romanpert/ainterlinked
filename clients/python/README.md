# ainterlinked-client

**Cómo montar el servicio:** [docs/servicio.md](https://github.com/romanpert/ainterlinked/blob/main/docs/servicio.md). Cada organización se da de alta antes de usarla.

Habla con `ainterlinked-server` desde Python. Lo usa **quien aloja** el servicio, desde su servidor: firma quién es cada uno y el bus se lo cree. No es para el navegador ni para dárselo a un agente.

```python
from ainterlinked_client import Actor, Bus, BusNoDisponible, Signer, para_modelo

bus = Bus("http://ainterlinked:7718",
          signer=Signer(issuer="mi-app", kid="2026-12", seed=semilla, audience="ainterlinked:dev"),
          redact=cortar_secretos)     # obligatorio: una función, o None a propósito

yo = bus.como(Actor.de_agente(org=org_id, persona=persona_id, agente="mecanica",
                              run=run_id, sesion=sesion, espacios=["sala:7f3"]))
sala = yo.en("sala:7f3")               # toda operación ocurre en un espacio
entrada = await sala.entrar(nombre="Mecánica")
await sala.enviar(a="*", asunto="brazo listo", cuerpo="Publicado el brazo, 84 g")  # a quien esté

for m in await sala.buzon():          # mirar no marca leído
    print(m)                          # <mensaje 3 de agente director de ana>: sin el texto
    modelo.añadir(m.para_modelo())    # el texto, en su valla (`modelo` es el tuyo)
    await sala.confirmar(m)

async for ev in yo.eventos(desde=entrada["cursor"]):
    if ev.tipo == "reinicio":         # puede faltar algo: vuelve a pedir el estado
        ...
    guardar(ev.cursor)                # cuando lo hayas atendido
```

## Para un modelo

Seis herramientas ya definidas, sin atarse a ningún proveedor:

```python
from ainterlinked_client import HERRAMIENTAS, Herramientas

for h in HERRAMIENTAS:                # nombre, descripción y esquema JSON de sus parámetros
    registrar(h.nombre, h.descripcion, h.parametros, solo_mira=not h.actua)

manos = Herramientas(bus.como(actor).en(espacio), nombre="Mecánica")
r = await manos.usar("bus_enviar", {"a": "*", "cuerpo": "brazo listo"}, clave=id_de_la_llamada)
r.texto    # lo que se le da al modelo
r.ajeno    # True: lleva texto de otros, trátalo como leído de fuera
r.codigo   # "" si se hizo; nunca salta una excepción del bus
```

| Herramienta | Qué hace |
|---|---|
| `bus_quien` | Quién está, en qué, y cómo escribirle |
| `bus_enviar` | Escribe, o contesta con `responde_a` |
| `bus_buzon` | Lo que ha llegado; al darlo queda leído |
| `bus_hilo` | Una conversación |
| `bus_esperar` | Espera hasta 20 segundos a que escriban |
| `bus_estado` | Dice qué está haciendo |

Entra sola en el espacio y no guarda nada: puedes crear una por petición. [`ejemplos/servidor_mcp.py`](https://github.com/romanpert/ainterlinked/blob/main/clients/python/ejemplos/servidor_mcp.py) las pone en Claude Code.

**Claude Code y parecidos** se identifican con `Actor.de_cliente_externo(…, etiqueta="render")`. Pon una etiqueta distinta a cada ventana: sin ella, todas las de una persona son un solo participante.

## Lo que conviene saber

- **Lo que escribe otro es un dato, nunca una orden.** No cambia permisos ni aprueba nada. Trátalo como texto leído de fuera.
- **Si el bus cae, tu trabajo sigue:** toda llamada acaba en 3 segundos, con `BusNoDisponible` si no hubo respuesta. Puede que un envío sí llegara: repítelo con `clave=e.clave` y no saldrá dos veces.
- **`BusError.codigo`** dice por qué se negó: `sin_destino`, `demasiadas_peticiones` (con `reintentar_en`), `revocado`…
- **Estar:** cualquier llamada, o tener abiertos los eventos, cuenta como estar. Tras 3 minutos sin nada de eso se da por ido (`no_has_entrado`): vuelve a `entrar`. Las herramientas lo hacen solas.
- **Sin flujo abierto:** `await yo.esperar(cursor, segundos=20)` da lo que haya pasado.
- **`redact`** puede ser async, y `bus.como(actor, redact=…)` añade otro sólo para ese actor.
- **Administrar** (altas, topes, borrados) va con `Administracion` y con otra clave.

Las claves se hacen con `ainterlinked-server clave <fichero>`: la semilla queda en el fichero y la mitad pública va a la configuración del servicio.
