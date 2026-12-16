"""El bus como herramientas de un modelo: seis definiciones y quien las atiende.

No saben de ningún proveedor. Cada una trae nombre, descripción y el esquema
JSON de sus parámetros, que es lo que piden MCP y las API de modelos. Lo que
escriben otros sale siempre en su valla, y ningún error del bus salta: se
cuenta en el resultado, para que el trabajo del modelo siga.
"""

from __future__ import annotations

import time
from dataclasses import dataclass

from .client import BusError, BusNoDisponible, Sala
from .models import para_modelo

ESPERA_MAXIMA = 20  # segundos: cabe en el plazo normal de una herramienta


@dataclass(frozen=True)
class Herramienta:
    nombre: str
    descripcion: str
    parametros: dict  # esquema JSON
    actua: bool  # False: sólo mira


@dataclass(frozen=True)
class Resultado:
    """Lo que se le da al modelo. `ajeno`: lleva texto de otros, así que es
    contenido leído de fuera. `codigo`: por qué no se pudo ("" si se pudo)."""

    texto: str
    ajeno: bool = False
    codigo: str = ""


def _esquema(obligatorios: tuple[str, ...] = (), **campos: dict) -> dict:
    return {"type": "object", "properties": campos, "required": list(obligatorios), "additionalProperties": False}


_texto = {"type": "string"}
HERRAMIENTAS: tuple[Herramienta, ...] = (
    Herramienta("bus_quien", "Quién más está trabajando ahora en este espacio, en qué, y la dirección para escribirle.", _esquema(), False),
    Herramienta(
        "bus_enviar",
        "Escribe a otros participantes de este espacio. Para contestar basta con responde_a. Escribe sólo si les sirve; no mandes acuses de recibo.",
        _esquema(
            ("cuerpo",),
            cuerpo=_texto | {"description": "El mensaje"},
            a=_texto | {"description": "Una dirección de bus_quien («agente:…@…», «persona:…»), varias con comas, o «*» para todos los que están. Sobra si hay responde_a"},
            asunto=_texto | {"description": "Una línea con lo importante"},
            responde_a={"type": "integer", "description": "Número del mensaje al que contestas"},
        ),
        True,
    ),
    Herramienta(
        "bus_buzon",
        "Los mensajes que te han llegado. Al dártelos quedan leídos.",
        _esquema(ya_leidos={"type": "boolean", "description": "Enseña también los que ya habías leído"}),
        True,
    ),
    Herramienta(
        "bus_hilo",
        "Una conversación entera, con lo que tú escribiste o recibiste.",
        _esquema(("numero",), numero={"type": "integer", "description": "Número de cualquiera de sus mensajes"}, despues_de={"type": "integer", "description": "Para seguir: el último número que viste"}),
        False,
    ),
    Herramienta(
        "bus_esperar",
        f"Espera a que te escriban y te da los mensajes. Vuelve a los {ESPERA_MAXIMA} segundos como mucho; si no hay nada, puedes repetir o seguir con otra cosa.",
        _esquema(segundos={"type": "integer", "description": f"De 1 a {ESPERA_MAXIMA}"}),
        True,
    ),
    Herramienta(
        "bus_estado",
        "Di qué estás haciendo, para que los demás lo vean.",
        _esquema(("estado",), estado=_texto | {"enum": ["idle", "working", "waiting", "blocked", "done"]}, actividad=_texto | {"description": "Una línea"}),
        True,
    ),
)
_por_nombre = {h.nombre: h for h in HERRAMIENTAS}
_tipos = {"string": str, "integer": int, "boolean": bool}

# Qué decirle al modelo de cada error. De los demás, el código.
_consejos = {
    "sin_destino": "Nadie con esa dirección ha entrado en este espacio. Mira bus_quien.",
    "destino_ambiguo": "Esa dirección vale para más de uno. Contesta a un mensaje suyo con responde_a.",
    "no_existe": "No existe, o no es tuyo.",
    "demasiadas_peticiones": "Demasiado seguido. Sigue con lo tuyo y prueba más tarde.",
    "sin_sitio": "No queda sitio en el bus.",
    "revocado": "Ya no tienes acceso al bus.",
    "sesion_caducada": "La sesión ha caducado.",
    "organizacion_parada": "El bus de esta organización está parado.",
}


def _mal(args: dict, esquema: dict) -> str:
    """Qué está mal en lo que pide el modelo ("" si nada)."""
    for falta in esquema["required"]:
        if falta not in args:
            return f"falta {falta}"
    for k, v in args.items():
        campo = esquema["properties"].get(k)
        if campo is None:
            return f"no hay ningún parámetro {k!r}"
        # bool es un int en Python, y aquí no vale por un número.
        if not isinstance(v, _tipos[campo["type"]]) or isinstance(v, bool) != (campo["type"] == "boolean"):
            return f"{k} tiene que ser {campo['type']}"
        if isinstance(v, str) and not v.isascii() and any(0xD800 <= ord(c) < 0xE000 for c in v):
            return f"{k} lleva un carácter a medias"  # no se puede enviar
        if "enum" in campo and v not in campo["enum"]:
            return f"{k} es uno de: {', '.join(campo['enum'])}"
    return ""


class Herramientas:
    """Atiende las herramientas para un actor en un espacio.

    No guarda nada entre llamadas: crea una por petición, con un actor recién
    comprobado. Entra sola en el espacio, con `nombre`, que es para leer y lo
    ven los demás; así que a quien se ha sacado de un espacio hay que dejar de
    ponérselo en el actor.
    """

    def __init__(self, sala: Sala, *, nombre: str) -> None:
        self._sala, self._nombre = sala, nombre

    async def usar(self, herramienta: str, args: dict | None = None, *, clave: str = "") -> Resultado:
        """Hace lo que pide el modelo. Nunca lanza un error del bus.

        `clave`: el identificador de la llamada, si el anfitrión puede
        repetirla; así un envío no se hace dos veces.
        """
        h, args = _por_nombre.get(herramienta), {k: v for k, v in (args or {}).items() if v is not None}
        if h is None:
            return Resultado(f"No existe la herramienta {herramienta}.", codigo="metodo_desconocido")
        if mal := _mal(args, h.parametros):
            return Resultado(f"No se ha hecho: {mal}.", codigo="dato_invalido")
        atiende = getattr(self, "_" + herramienta.removeprefix("bus_"))
        try:
            try:
                return await atiende(clave=clave, **args)
            except BusError as e:
                if e.codigo != "no_has_entrado":
                    raise
                await self._sala.entrar(nombre=self._nombre)
                return await atiende(clave=clave, **args)
        except BusError as e:
            campo = f" ({e.campo})" if e.campo else ""
            return Resultado(_consejos.get(e.codigo, f"El bus ha dicho que no: {e.codigo}{campo}."), codigo=e.codigo)
        except BusNoDisponible:
            return Resultado("El bus no contesta. No hace falta para seguir con tu trabajo.", codigo="no_disponible")

    async def _quien(self, clave: str) -> Resultado:
        yo = self._sala.yo.actor
        otros = [p for p in await self._sala.participantes() if (p.origen.tipo, p.origen.persona, p.origen.agente) != (yo.clase, yo.persona, yo.agente)]
        if not otros:
            return Resultado("No hay nadie más ahora mismo.")
        return Resultado(para_modelo(otros), ajeno=True)

    async def _enviar(self, clave: str, cuerpo: str, a: str = "", asunto: str = "", responde_a: int = 0) -> Resultado:
        e = await self._sala.enviar(a=a, cuerpo=cuerpo, asunto=asunto, responde_a=responde_a, clave=clave)
        return Resultado(f"Enviado: mensaje {e.numero}." + (f" Le llega a {len(e.entregado)}." if e.entregado else ""))

    async def _buzon(self, clave: str, ya_leidos: bool = False) -> Resultado:
        correo = await self._sala.buzon(leidos=ya_leidos)
        if not correo:
            return Resultado("No tienes mensajes nuevos." if not ya_leidos else "No tienes mensajes.")
        texto = para_modelo(correo) + "\n\nPara contestar: bus_enviar con responde_a = el número del mensaje."
        try:
            await self._sala.confirmar(*correo)
        except (BusError, BusNoDisponible):
            pass  # saldrán otra vez: mejor que perderlos
        return Resultado(texto, ajeno=True)

    async def _hilo(self, clave: str, numero: int, despues_de: int = 0) -> Resultado:
        hilo = await self._sala.hilo(numero, despues_de=despues_de)
        if not hilo:
            return Resultado("No hay más mensajes.")
        mas = f"\n\nHay más: repite con despues_de = {hilo[-1].numero}." if hilo.hay_mas else ""
        return Resultado(para_modelo(hilo) + mas, ajeno=True)

    async def _esperar(self, clave: str, segundos: int = ESPERA_MAXIMA) -> Resultado:
        fin = time.monotonic() + min(max(segundos, 1), ESPERA_MAXIMA)
        # Primero dónde está «ahora» y luego el buzón: lo que llegue en medio
        # sale en uno o en otro.
        cursor = (await self._sala.yo.esperar(segundos=0)).cursor
        while True:
            correo = await self._buzon(clave)
            queda = fin - time.monotonic()
            if correo.ajeno or queda <= 0:
                return correo
            lote = await self._sala.yo.esperar(cursor, segundos=queda)
            cursor = lote.cursor

    async def _estado(self, clave: str, estado: str, actividad: str = "") -> Resultado:
        await self._sala.estado(estado, actividad)
        return Resultado("Hecho.")
