"""Quién llama: lo firma quien aloja, en un pase corto por petición."""

from __future__ import annotations

import base64
import hashlib
import json
import time
import uuid
from dataclasses import dataclass, field

from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PrivateKey

VIDA = 300  # segundos; el servicio no acepta más
VIDA_ADMIN = 60
LEER, ACTUAR = "leer", "actuar"


@dataclass(frozen=True)
class Actor:
    """Alguien, en una organización, con los espacios donde puede estar.

    Se construye con lo que el anfitrión ya ha comprobado (su sesión, la firma
    del run), nunca con el cuerpo de una petición.
    """

    org: str
    persona: str
    espacios: tuple[str, ...]
    clase: str
    agente: str = ""
    run: str = ""
    sesion: str = field(default="", repr=False)  # puede llevar un correo
    permisos: tuple[str, ...] = (LEER, ACTUAR)
    # Cuándo caduca aquello de lo que sale (la firma del run, la sesión), en
    # segundos desde 1970: el pase no vive más.
    caduca: float | None = None

    def __post_init__(self) -> None:
        for nombre in ("espacios", "permisos"):
            valor = getattr(self, nombre)
            if isinstance(valor, str):  # tuple("asm:1") serían cinco espacios
                raise TypeError(f"{nombre} es una lista, no un texto")
            object.__setattr__(self, nombre, tuple(valor))
        if not self.org or not self.persona or not self.espacios:
            raise ValueError("hacen falta organización, persona y al menos un espacio")

    @classmethod
    def de_persona(cls, *, org: str, persona: str, espacios, **mas) -> Actor:
        return cls(org=org, persona=persona, espacios=espacios, clase="persona", **mas)

    @classmethod
    def de_agente(cls, *, org: str, persona: str, agente: str, run: str, sesion: str, espacios, **mas) -> Actor:
        """Un agente que trabaja para una persona. No es esa persona."""
        return cls(org=org, persona=persona, espacios=espacios, clase="agente", agente=agente, run=run, sesion=sesion, **mas)

    @classmethod
    def de_cliente_externo(cls, *, org: str, persona: str, agente: str, sesion: str, espacios, **mas) -> Actor:
        """Claude Code y parecidos, conectados por una persona."""
        return cls(org=org, persona=persona, espacios=espacios, clase="cliente_externo", agente=agente, sesion=sesion, **mas)


def _b64(b: bytes) -> str:
    return base64.urlsafe_b64encode(b).rstrip(b"=").decode()


class Signer:
    """Firma pases. La semilla no sale de aquí ni se enseña al imprimirlo."""

    def __init__(self, *, issuer: str, kid: str, seed: bytes | str, audience: str) -> None:
        if isinstance(seed, str):  # como la escribe «ainterlinked-server clave»
            seed = base64.urlsafe_b64decode(seed.strip() + "=" * (-len(seed.strip()) % 4))
        if len(seed) != 32:
            raise ValueError("la semilla son 32 bytes")
        if not issuer or not kid or not audience:
            raise ValueError("hacen falta issuer, kid y audience")
        self._clave = Ed25519PrivateKey.from_private_bytes(seed)
        self.issuer, self.kid, self.audience = issuer, kid, audience

    def __repr__(self) -> str:
        return f"<Signer {self.issuer}/{self.kid} para {self.audience}>"

    def _firma(self, datos: dict) -> str:
        cabeza = _b64(json.dumps({"alg": "EdDSA", "kid": self.kid}).encode()) + "." + _b64(json.dumps(datos).encode())
        return cabeza + "." + _b64(self._clave.sign(cabeza.encode()))

    def _comun(self, org: str, persona: str, clase: str, caduca: float) -> dict:
        ahora = int(time.time())
        fin = min(ahora + VIDA, int(caduca))
        if fin <= ahora:
            raise ValueError("aquello de lo que sale el pase ya ha caducado")
        return {"iss": self.issuer, "aud": self.audience, "org": org, "kind": clase, "sub": persona, "iat": ahora, "exp": fin, "jti": uuid.uuid4().hex}

    def pase(self, a: Actor) -> str:
        datos = self._comun(a.org, a.persona, a.clase, a.caduca if a.caduca is not None else time.time() + VIDA)
        datos |= {"spaces": list(a.espacios), "caps": list(a.permisos)}
        datos |= {k: v for k, v in (("agent", a.agente), ("run", a.run), ("sid", a.sesion)) if v}
        return self._firma(datos)

    def pase_de_administracion(self, *, org: str, persona: str, operacion: str, cuerpo: bytes) -> str:
        """Para una operación, un contenido y una sola vez."""
        datos = self._comun(org, persona, "persona", time.time() + VIDA_ADMIN)
        datos |= {"caps": [operacion], "digest": hashlib.sha256(cuerpo).hexdigest()}
        return self._firma(datos)
