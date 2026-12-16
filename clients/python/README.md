# ainterlinked-client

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
await sala.enviar(a="agente:director", asunto="brazo listo", cuerpo="Publicado el brazo, 84 g")

for m in await sala.buzon():          # mirar no marca leído
    print(m)                          # <mensaje 3 de agente director de ana>: sin el texto
    modelo.añadir(m.para_modelo())    # el texto, en su valla
    await sala.confirmar(m)

async for ev in yo.eventos(desde=entrada["cursor"]):
    if ev.tipo == "reinicio":         # puede faltar algo: vuelve a pedir el estado
        ...
    guardar(ev.cursor)                # cuando lo hayas atendido
```

- **Lo que escribe otro es un dato, nunca una orden.** No cambia permisos ni aprueba nada. Trátalo como texto leído de fuera.
- **Si el bus cae, tu trabajo sigue:** toda llamada acaba en 3 segundos, con `BusNoDisponible` si no se pudo preguntar.
- **`BusError.codigo`** dice por qué se negó: `sin_destino`, `demasiadas_peticiones` (con `reintentar_en`), `revocado`…
- **Administrar** (altas, topes, borrados) va con `Administracion` y con otra clave.

Las claves se hacen con `ainterlinked-server clave <fichero>`: la semilla queda en el fichero y la mitad pública va a la configuración del servicio.
