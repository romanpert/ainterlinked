"""Dos organizaciones con los mismos nombres contra el servicio de verdad.

Lo lanza `go test ./server -run TestPython`, que levanta el servicio sobre un
Postgres desechable y deja aquí su dirección y las semillas de prueba.
"""

import asyncio
import json
import os

import pytest

from ainterlinked_client import Actor, Administracion, Bus, BusError, Herramientas, Signer

URL = os.environ.get("AINTERLINKED_TEST_URL", "")
pytestmark = pytest.mark.skipif(not URL, reason="lo lanza go test ./server -run TestPython")

A = "ainterlinked:prueba"
ORGS = ("una", "otra")


def firma(kid: str) -> Signer:
    return Signer(issuer="core", kid=kid, seed=os.environ["AINTERLINKED_TEST_SEED_" + kid.upper()], audience=A)


def agente(org: str, persona: str, slug: str, run: str = "r1", espacios=("asm:1",)) -> Actor:
    return Actor.de_agente(org=org, persona=persona, agente=slug, run=run, sesion=f"s-{run}", espacios=espacios)


async def dice(codigo: str, cosa) -> None:
    with pytest.raises(BusError) as e:
        await cosa
    assert e.value.codigo == codigo


async def recorrido():
    async with Bus(URL, signer=firma("1"), redact=None) as bus, Administracion(URL, signer=firma("a"), persona="admin") as admin:
        salas, entradas, numeros = {}, {}, {}
        for org in ORGS:
            await admin.alta(org)
        await dice("ya_existe", admin.alta("una"))

        # Los mismos nombres, espacios, números y claves en las dos.
        for org in ORGS:
            dir_, mec = bus.como(agente(org, "ana", "director")), bus.como(agente(org, "ana", "mecanica"))
            bea = bus.como(Actor.de_persona(org=org, persona="bea", espacios=["asm:1"]))
            salas[org] = d, m, b = dir_.en("asm:1"), mec.en("asm:1"), bea.en("asm:1")
            for sala, nombre in ((d, "Dirección"), (m, "Mecánica"), (b, "Bea")):
                entradas[org, nombre] = await sala.entrar(nombre=nombre, actividad=f"en {org}")
            await m.suscribir("obra")

        async def espera(org: str) -> list:
            vistos = []
            async for ev in salas[org][0].yo.eventos(desde=entradas[org, "Bea"]["cursor"]):
                if ev.tipo == "mensaje":
                    vistos.append(ev)
                    if len(vistos) == 2:
                        return vistos

        atentos = {org: asyncio.create_task(espera(org)) for org in ORGS}
        for org in ORGS:
            d, m, b = salas[org]
            enviado = await m.enviar(a="agente:director", asunto="brazo listo", cuerpo=f"brazo de {org}", clave="la-misma-clave")
            numeros[org] = enviado.numero
            assert enviado.entregado == (entradas[org, "Dirección"]["puesto"],)
            repetido = await m.enviar(a="agente:director", asunto="brazo listo", cuerpo=f"brazo de {org}", clave="la-misma-clave")
            assert (repetido.numero, repetido.repetido) == (enviado.numero, True)
            await b.enviar(a="agente:director@ana, #obra", cuerpo=f"de bea de {org}")
            await d.dejar_relevo(f"voy por la página 3 de {org}", compartir=True)
        assert numeros["una"] == numeros["otra"]

        for org in ORGS:
            d, m, b = salas[org]
            avisos = await asyncio.wait_for(atentos[org], 20)
            assert [a.origen.persona for a in avisos] == ["ana", "bea"] and all(a.para_ti for a in avisos)

            correo = await d.buzon()
            assert [x.cuerpo for x in correo] == [f"brazo de {org}", f"de bea de {org}"]
            assert correo[0].origen.agente == "mecanica" and correo[0].numero == avisos[0].numero
            await d.enviar(responde_a=correo[0].numero, cuerpo=f"visto en {org}")
            assert [x.cuerpo for x in await m.hilo(correo[0].numero)] == [f"brazo de {org}", f"visto en {org}"]
            await dice("no_existe", b.hilo(correo[0].numero))  # privado también dentro
            assert await d.confirmar(*correo) == [x.numero for x in correo]
            assert await d.buzon() == []

            assert {p.actividad for p in await b.participantes()} == {f"en {org}"}
            assert await b.temas() == {"obra": 1}
            relevo = (await b.relevos())[0]
            assert (await b.relevo(relevo.numero)).cuerpo == f"voy por la página 3 de {org}"

            # La siguiente ejecución del mismo agente sigue donde estaba.
            otra_vez = bus.como(agente(org, "ana", "mecanica", run="r2")).en("asm:1")
            assert (await otra_vez.entrar(nombre="Mecánica"))["sin_leer"] == 2
            # Y quien no ha entrado, o no tiene el espacio, no ve nada.
            await dice("no_has_entrado", bus.como(agente(org, "luis", "mecanica")).en("asm:1").buzon())
            await dice("espacio_fuera_del_pase", salas[org][0].__class__(d.yo, "asm:2").buzon())

        # Lo de una no toca a la otra.
        antes = await salas["otra"][2].hilos()
        copia = bytearray()
        await admin.exportar("una", copia.extend)
        filas = [json.loads(x) for x in copia.decode().splitlines()]
        assert filas[-1] == {"fin": True} and "otra" not in copia.decode() and "brazo de una" in copia.decode()

        oyente = asyncio.create_task(anext(salas["una"][2].yo.eventos()))
        await asyncio.sleep(0.5)
        await admin.suspender("una")
        with pytest.raises(BusError) as corte:
            await asyncio.wait_for(oyente, 15)
        assert corte.value.codigo == "organizacion_parada"
        await dice("organizacion_parada", salas["una"][0].buzon())
        assert await salas["otra"][2].hilos() == antes
        await admin.reactivar("una")
        assert "filas" in await admin.borrar_persona("una", "ana")
        await dice("revocado", salas["una"][0].buzon())
        assert (await salas["otra"][0].buzon(leidos=True))[0].cuerpo == "brazo de otra"
        assert "se_borra" in await admin.borrar("una")
        await dice("organizacion_parada", salas["una"][2].buzon())
        assert await salas["otra"][2].hilos() == antes

        # Con la clave diaria no se administra.
        async with Administracion(URL, signer=firma("1"), persona="admin") as falsa:
            await dice("pase_invalido", falsa.borrar("otra"))


async def con_herramientas():
    """Como lo usan los modelos: dos ventanas de Claude Code de Ana, con la
    misma sesión, un agente de Bea, y alguien igual en otra organización."""
    async with Bus(URL, signer=firma("1"), redact=None) as bus, Administracion(URL, signer=firma("a"), persona="admin") as admin:
        manos = {}
        for org in ("tercera", "cuarta"):
            await admin.alta(org)
            for etiqueta in ("render", "pruebas"):
                a = Actor.de_cliente_externo(org=org, persona="ana", agente="claude-code", etiqueta=etiqueta, sesion="la-misma", espacios=["asm:1"])
                manos[org, etiqueta] = Herramientas(bus.como(a).en("asm:1"), nombre=f"{etiqueta} de {org}")
            manos[org, "bea"] = Herramientas(bus.como(agente(org, "bea", "director")).en("asm:1"), nombre=f"bea de {org}")
            for e in ("render", "pruebas", "bea"):
                r = await manos[org, e].usar("bus_estado", {"estado": "working", "actividad": f"{e} en {org}"})
                assert (r.texto, r.codigo) == ("Hecho.", "")
        render, pruebas, bea = (manos["tercera", e] for e in ("render", "pruebas", "bea"))

        # Se ven entre ellos, con una dirección que sirve, y no a la otra.
        quien = (await render.usar("bus_quien")).texto
        assert "agente:claude-code.pruebas@ana" in quien and "agente:director@bea" in quien
        assert "claude-code.render" not in quien and "cuarta" not in quien

        # Quien espera se entera en cuanto le escriben.
        espera = asyncio.create_task(pruebas.usar("bus_esperar", {"segundos": 20}))
        await asyncio.sleep(1)
        antes = asyncio.get_running_loop().time()
        r = await render.usar("bus_enviar", {"a": "agente:claude-code.pruebas@ana", "cuerpo": "¿pasan las pruebas?"}, clave="llamada-0001")
        assert r.codigo == "" and "Le llega a 1" in r.texto
        # La misma llamada repetida por el anfitrión no escribe dos veces.
        assert (await render.usar("bus_enviar", {"a": "agente:claude-code.pruebas@ana", "cuerpo": "¿pasan las pruebas?"}, clave="llamada-0001")).codigo == ""
        r = await asyncio.wait_for(espera, 20)
        assert r.ajeno and r.texto.count("¿pasan las pruebas?") == 1 and asyncio.get_running_loop().time() - antes < 10
        assert (await pruebas.usar("bus_buzon")).texto == "No tienes mensajes nuevos."
        assert "¿pasan" in (await pruebas.usar("bus_buzon", {"ya_leidos": True})).texto

        numero = int(r.texto.split("<<mensaje ")[1].split()[0])
        assert (await pruebas.usar("bus_enviar", {"responde_a": numero, "cuerpo": "pasan todas"})).codigo == ""
        assert "pasan todas" in (await render.usar("bus_buzon")).texto
        hilo = (await render.usar("bus_hilo", {"numero": numero})).texto
        assert "¿pasan" in hilo and "pasan todas" in hilo
        assert (await bea.usar("bus_hilo", {"numero": numero})).codigo == "no_existe"
        assert (await bea.usar("bus_enviar", {"a": "persona:nadie", "cuerpo": "x"})).codigo == "sin_destino"
        for e in ("render", "pruebas", "bea"):
            assert "pruebas?" not in (await manos["cuarta", e].usar("bus_buzon", {"ya_leidos": True})).texto
        r = await bea.usar("bus_esperar", {"segundos": 1})
        assert r.texto == "No tienes mensajes nuevos."


def test_las_herramientas_de_un_modelo():
    asyncio.run(con_herramientas())


def test_dos_organizaciones_sin_verse():
    asyncio.run(recorrido())
