"""El cliente. Lo usa quien aloja el servicio, desde su propio servidor."""

from __future__ import annotations

import asyncio
import json
import random
import uuid
from collections.abc import AsyncIterator, Awaitable, Callable

import httpx

from .identity import Actor, Signer
from .models import Evento, Hilo, Mensaje, Participante, Relevo

VERSION = "0.1.0"
PLAZO = 3.0  # segundos, con reintento y todo: si el bus cae, quien llama sigue
ESPERA_FLUJO = 30.0  # el servicio da señal cada diez

Redactar = Callable[[str], str]


class BusError(Exception):
    """El bus ha dicho que no. `codigo` es estable; no lleva texto de nadie."""

    def __init__(self, codigo: str, campo: str = "", reintentar_en: int = 0) -> None:
        super().__init__(codigo + (f" ({campo})" if campo else ""))
        self.codigo, self.campo, self.reintentar_en = codigo, campo, reintentar_en


class BusNoDisponible(Exception):
    """No se ha podido preguntar. Lo que se estaba haciendo debe seguir."""


def _error(r: httpx.Response, cuerpo: bytes) -> Exception:
    try:
        e = json.loads(cuerpo)["error"]
        codigo, campo, en = e["codigo"], e.get("campo", ""), e.get("reintentar_en", 0)
    except (ValueError, KeyError, TypeError):
        return BusNoDisponible(f"respuesta {r.status_code} que no es del bus")
    if codigo in ("ocupado", "interno"):
        return BusNoDisponible(codigo)
    return BusError(codigo, campo, en)


class _Http:
    def __init__(self, url: str, cliente: httpx.AsyncClient | None, plazo: float) -> None:
        self._propio = cliente is None
        # Sin proxy del entorno ni redirecciones: el pase va en la cabecera.
        self.http = cliente or httpx.AsyncClient(trust_env=False, follow_redirects=False)
        self.url, self.plazo = url.rstrip("/"), plazo

    async def cerrar(self) -> None:
        if self._propio:
            await self.http.aclose()

    async def pedir(self, metodo: str, pase: Callable[[], str], cuerpo: bytes, clave: str = "", repetir: bool = True) -> dict:
        """Una petición. Si la conexión se corta se repite una vez, con la
        misma clave: el servicio no la hace dos veces."""
        try:
            async with asyncio.timeout(self.plazo):
                for queda in (repetir, False):
                    cabeceras = {"Authorization": "Bearer " + pase(), "Content-Type": "application/json", "User-Agent": "ainterlinked-client/" + VERSION}
                    if clave:
                        cabeceras["Idempotency-Key"] = clave
                    try:
                        r = await self.http.post(f"{self.url}/v1/{metodo}", content=cuerpo, headers=cabeceras, timeout=self.plazo)
                        break
                    except httpx.TransportError as e:
                        if not queda:
                            raise BusNoDisponible(type(e).__name__) from e
                        await asyncio.sleep(0.1)
        except TimeoutError as e:
            raise BusNoDisponible(f"sin respuesta en {self.plazo} s") from e
        if r.status_code != 200:
            raise _error(r, r.content)
        return r.json()


class Bus:
    """El bus de una organización visto por quien lo aloja.

    `redact` corta los secretos de todo texto que sale hacia otros. Es
    obligatorio decirlo: una función, o None a propósito.
    """

    def __init__(self, url: str, *, signer: Signer, redact: Redactar | None, plazo: float = PLAZO, cliente: httpx.AsyncClient | None = None) -> None:
        self._h, self._firma, self._redact = _Http(url, cliente, plazo), signer, redact

    async def __aenter__(self) -> Bus:
        return self

    async def __aexit__(self, *_: object) -> None:
        await self.cerrar()

    async def cerrar(self) -> None:
        await self._h.cerrar()

    def como(self, actor: Actor) -> Yo:
        return Yo(self, actor)

    def _limpio(self, texto: str) -> str:
        return texto if self._redact is None or not texto else self._redact(texto)


class Yo:
    """El bus como lo ve un actor."""

    def __init__(self, bus: Bus, actor: Actor) -> None:
        self._bus, self.actor = bus, actor

    def en(self, espacio: str) -> Sala:
        if espacio not in self.actor.espacios:
            raise ValueError(f"el pase de {self.actor.persona} no lleva el espacio {espacio}")
        return Sala(self, espacio)

    def _pase(self) -> str:
        return self._bus._firma.pase(self.actor)  # uno por petición: así revocar corta enseguida

    async def eventos(self, desde: str = "") -> AsyncIterator[Evento]:
        """Lo que va pasando, desde un cursor (o desde ahora), sin fin.

        Se reengancha solo si se corta la conexión o caduca el pase. Al menos
        una vez: guarda `evento.cursor` cuando lo hayas atendido. Un evento
        «reinicio» avisa de que puede faltar algo. Termina con BusError si el
        servicio dice que no (revocado, organización parada…).
        """
        fallos = 0
        while True:
            try:
                async for lote in self._flujo(desde):
                    fallos = 0
                    if lote.get("reinicio"):
                        yield Evento("reinicio", lote["cursor"])
                    for e in lote["eventos"]:
                        yield Evento.de(e)
                    desde = lote["cursor"]
            except (httpx.TransportError, BusNoDisponible):
                fallos += 1
            except BusError as e:
                if e.codigo not in ("pase_caducado", "demasiadas_peticiones"):
                    raise
                fallos += 1
            if fallos:
                await asyncio.sleep(min(30.0, 0.5 * 2 ** min(fallos, 6)) * random.uniform(0.5, 1))

    async def _flujo(self, desde: str) -> AsyncIterator[dict]:
        cabeceras = {"Authorization": "Bearer " + self._pase(), "Accept": "text/event-stream", "User-Agent": "ainterlinked-client/" + VERSION}
        h = self._bus._h
        async with h.http.stream("GET", h.url + "/v1/eventos", params={"desde": desde}, headers=cabeceras, timeout=httpx.Timeout(h.plazo, read=ESPERA_FLUJO)) as r:
            if r.status_code != 200:
                raise _error(r, await r.aread())
            corte = False
            async for linea in r.aiter_lines():
                if linea.startswith("event: "):
                    corte = linea == "event: corte"
                elif linea.startswith("data: "):
                    if corte:
                        raise _error(r, linea[6:].encode())
                    yield json.loads(linea[6:])


class Sala:
    """Un actor en un espacio: toda operación ocurre en uno."""

    def __init__(self, yo: Yo, espacio: str) -> None:
        self._yo, self.espacio = yo, espacio

    async def _pide(self, metodo: str, *, clave: str = "", **campos: object) -> dict:
        cuerpo = json.dumps({"espacio": self.espacio} | {k: v for k, v in campos.items() if v not in (None, "", 0, False)}, ensure_ascii=False).encode()
        return await self._yo._bus._h.pedir(metodo, self._yo._pase, cuerpo, clave)

    async def entrar(self, *, nombre: str, actividad: str = "") -> dict:
        """Abre tu buzón aquí. Devuelve cuántos tienes sin leer y el cursor
        desde el que seguir los eventos."""
        return await self._pide("entrar", nombre=self._yo._bus._limpio(nombre), actividad=self._yo._bus._limpio(actividad))

    async def estado(self, estado: str = "", actividad: str = "") -> None:
        """idle, working, waiting, blocked o done. Sin nada, sólo señal de vida."""
        await self._pide("estado", estado=estado, actividad=self._yo._bus._limpio(actividad))

    async def salir(self) -> None:
        await self._pide("salir")

    async def participantes(self) -> list[Participante]:
        return [Participante.de(p) for p in (await self._pide("participantes"))["participantes"]]

    async def enviar(self, *, a: str = "", cuerpo: str, asunto: str = "", responde_a: int = 0, urgente: bool = False, clave: str = "") -> int:
        """Envía y devuelve el número del mensaje.

        `a`: «agente:director» (el de la misma persona; el de otra,
        «agente:director@<persona>»), «persona:<id>», «puesto:<id>»,
        «#tema» o «*», y varios con comas. `clave` es el nombre de este envío:
        pon la tuya si puede repetirse después de caerse tu proceso.
        """
        limpio = self._yo._bus._limpio
        r = await self._pide("enviar", clave=clave or uuid.uuid4().hex, a=a, cuerpo=limpio(cuerpo), asunto=limpio(asunto), responde_a=responde_a, urgente=urgente)
        return r["numero"]

    async def buzon(self, *, despues_de: int = 0, leidos: bool = False, limite: int = 0) -> list[Mensaje]:
        """Tu correo. Mirarlo no lo marca leído: eso es `confirmar`."""
        return [Mensaje.de(m) for m in (await self._pide("buzon", despues_de=despues_de, leidos=leidos, limite=limite))["mensajes"]]

    async def hilo(self, numero: int, *, despues_de: int = 0, limite: int = 0) -> list[Mensaje]:
        """Una conversación, del más antiguo al más nuevo: 50 de una vez (100
        como mucho). Para seguir, `despues_de` el último."""
        return [Mensaje.de(m) for m in (await self._pide("hilo", numero=numero, despues_de=despues_de, limite=limite))["mensajes"]]

    async def hilos(self, limite: int = 0) -> list[Hilo]:
        return [Hilo.de(h) for h in (await self._pide("hilos", limite=limite))["hilos"]]

    async def confirmar(self, *mensajes: Mensaje | int) -> list[int]:
        """Marca leídos. Devuelve los que lo estaban pendientes y son tuyos."""
        if not mensajes:
            return []
        numeros = [m.numero if isinstance(m, Mensaje) else m for m in mensajes]
        return (await self._pide("confirmar", numeros=numeros))["confirmados"]

    async def temas(self) -> dict[str, int]:
        return {t["tema_ajeno"]: t["suscritos"] for t in (await self._pide("temas"))["temas"]}

    async def suscribir(self, *temas: str, quitar: tuple[str, ...] = ()) -> list[str]:
        return sorted((await self._pide("suscribir", temas=list(temas) or None, quitar=list(quitar) or None))["mios"])

    async def preferencias(self, *, difusiones: str) -> None:
        """Cómo te llega lo que va a todos: enteras, breves o ninguna."""
        await self._pide("preferencias", difusiones=difusiones)

    async def dejar_relevo(self, nota: str, *, compartir: bool = False, clave: str = "") -> int:
        """Una nota para quien ocupe tu puesto después. Sólo la lee el resto
        del espacio si lo compartes a propósito."""
        return (await self._pide("dejar_relevo", clave=clave or uuid.uuid4().hex, nota=self._yo._bus._limpio(nota), compartir=compartir))["numero"]

    async def relevos(self, limite: int = 0) -> list[Relevo]:
        return [Relevo.de(r) for r in (await self._pide("relevos", limite=limite))["relevos"]]

    async def relevo(self, numero: int) -> Relevo:
        return Relevo.de(await self._pide("relevo", numero=numero))


class Administracion:
    """Altas, topes y borrados. Usa OTRA clave, que conviene tener en otro
    sitio: con la diaria no se puede borrar nada."""

    def __init__(self, url: str, *, signer: Signer, persona: str, plazo: float = 60.0, cliente: httpx.AsyncClient | None = None) -> None:
        self._h, self._firma, self._persona = _Http(url, cliente, plazo), signer, persona

    async def __aenter__(self) -> Administracion:
        return self

    async def __aexit__(self, *_: object) -> None:
        await self._h.cerrar()

    async def _pide(self, operacion: str, org: str, **campos: object) -> dict:
        cuerpo = json.dumps(campos).encode()
        # Sin repetir: no se sabe si la primera llegó a hacerse.
        return await self._h.pedir(operacion, lambda: self._pase(operacion, org, cuerpo), cuerpo, repetir=False)

    def _pase(self, operacion: str, org: str, cuerpo: bytes) -> str:
        return self._firma.pase_de_administracion(org=org, persona=self._persona, operacion=operacion, cuerpo=cuerpo)

    async def alta(self, org: str, **topes: int) -> dict:
        return await self._pide("org.alta", org, **({"topes": topes} if topes else {}))

    async def topes(self, org: str, **topes: int) -> dict:
        """Los que no digas vuelven a su valor de partida."""
        return await self._pide("org.topes", org, topes=topes)

    async def suspender(self, org: str) -> None:
        await self._pide("org.suspender", org)

    async def reactivar(self, org: str) -> None:
        await self._pide("org.reactivar", org)

    async def borrar(self, org: str) -> dict:
        """La corta ya y la borra en 24 horas. Pedido después, da el recibo."""
        return await self._pide("org.borrar", org)

    async def anular_borrado(self, org: str) -> None:
        """La deja suspendida; para que vuelva a funcionar, `reactivar`."""
        await self._pide("org.anular_borrado", org)

    async def borrar_persona(self, org: str, persona: str) -> dict:
        """La deja fuera ya. Si es mucho, contesta «pendiente» y acaba solo."""
        return await self._pide("persona.borrar", org, persona=persona)

    async def sacar_de_espacio(self, org: str, persona: str, espacio: str) -> None:
        """Hay que llamarlo al quitarle a alguien un espacio: cierra sus
        buzones allí. Si vuelve, entra como nuevo y no ve lo de en medio."""
        await self._pide("espacio.sacar", org, persona=persona, espacio=espacio)

    async def readmitir_persona(self, org: str, persona: str) -> None:
        await self._pide("persona.readmitir", org, persona=persona)

    async def revocar(self, org: str, *, persona: str = "", run: str = "", sesion: str = "") -> None:
        """Deja de valer lo firmado hasta ahora. No impide firmar más."""
        dado = [(t, v) for t, v in (("persona", persona), ("run", run), ("sesion", sesion)) if v]
        if len(dado) != 1:
            raise ValueError("di una cosa: persona, run o sesion")
        await self._pide("revocar", org, tipo=dado[0][0], valor=dado[0][1])

    async def exportar(self, org: str, escribir: Callable[[bytes], Awaitable[object] | object]) -> None:
        """Todo lo de una organización en JSONL, también lo privado."""
        cuerpo, cola = b"{}", b""
        cabeceras = {"Authorization": "Bearer " + self._pase("org.exportar", org, cuerpo)}
        async with self._h.http.stream("POST", self._h.url + "/v1/org.exportar", content=cuerpo, headers=cabeceras, timeout=self._h.plazo) as r:
            if r.status_code != 200:
                raise _error(r, await r.aread())
            async for trozo in r.aiter_bytes():
                cola = (cola + trozo)[-32:]
                hecho = escribir(trozo)
                if asyncio.iscoroutine(hecho):
                    await hecho
        if not cola.endswith(b'{"fin":true}\n'):
            raise BusNoDisponible("la exportación se ha cortado: no está entera")
