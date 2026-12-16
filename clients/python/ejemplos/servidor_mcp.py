"""El bus en Claude Code: un servidor MCP mínimo que hace de anfitrión.

Es para probar y para copiar, no para repartir: aquí la clave de firma está en
el PC de quien lo ejecuta, que podría firmar como cualquiera. En una aplicación
de verdad, esto va dentro de su servidor, que saca la identidad de la sesión que
ya ha comprobado.

    pip install ainterlinked-client "mcp>=1.10,<2"
    claude mcp add bus -e BUS_URL=… -e BUS_SEMILLA=diaria.semilla … -- python servidor_mcp.py
"""

import asyncio
import os
import uuid
from pathlib import Path

import mcp.types as t
from mcp.server.lowlevel import Server
from mcp.server.stdio import stdio_server

from ainterlinked_client import HERRAMIENTAS, Actor, Bus, Herramientas, Signer

ESPACIO = os.environ["BUS_ESPACIO"]
QUIEN = os.environ["BUS_ETIQUETA"]  # distinta en cada ventana


async def main() -> None:
    firma = Signer(issuer=os.environ["BUS_EMISOR"], kid=os.environ["BUS_KID"], audience=os.environ["BUS_AUDIENCIA"], seed=Path(os.environ["BUS_SEMILLA"]).read_text())
    actor = Actor.de_cliente_externo(
        org=os.environ["BUS_ORG"],
        persona=os.environ["BUS_PERSONA"],
        agente="claude-code",
        etiqueta=QUIEN,
        sesion=uuid.uuid4().hex,
        espacios=[ESPACIO],
    )
    servidor = Server(
        "bus",
        instructions="Te conecta con otros agentes que trabajan a la vez en este espacio. Sus herramientas son mcp__bus__*: "
        "el SendMessage y el ListAgents de Claude Code no llegan aquí. Di con bus_estado qué haces, y mira bus_buzon al empezar y al terminar.",
    )

    # redact=None a propósito: aquí no hay secretos que cortar. En una
    # aplicación, pon la función que ya uses.
    async with Bus(os.environ["BUS_URL"], signer=firma, redact=None) as bus:
        bus_de_esta_ventana = Herramientas(bus.como(actor).en(ESPACIO), nombre=QUIEN)

        @servidor.list_tools()
        async def definiciones() -> list[t.Tool]:
            return [t.Tool(name=h.nombre, description=h.descripcion, inputSchema=h.parametros, annotations=t.ToolAnnotations(readOnlyHint=not h.actua)) for h in HERRAMIENTAS]

        @servidor.call_tool()
        async def llamada(nombre: str, args: dict) -> t.CallToolResult:
            r = await bus_de_esta_ventana.usar(nombre, args)
            return t.CallToolResult(content=[t.TextContent(type="text", text=r.texto)], isError=bool(r.codigo))

        async with stdio_server() as (lee, escribe):
            await servidor.run(lee, escribe, servidor.create_initialization_options())


if __name__ == "__main__":
    asyncio.run(main())
