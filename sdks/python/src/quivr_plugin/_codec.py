"""Conversion between generated dataclass models and JSON-compatible values.

Decoding checks shapes and types; full JSON Schema validation (patterns, bounds)
is done separately by quivr_plugin.schema against the contract schemas.
"""
from __future__ import annotations

import dataclasses
import keyword
import threading
import types
import typing
from typing import Any, Literal, Self, Union

from .credential import Credential, REDACTED


class Model:
    """Base class of every generated Plugin Protocol model."""

    @classmethod
    def from_dict(cls, data: Any) -> Self:
        """Decode a JSON object into this model; raises ValueError on a shape mismatch."""
        return _decode_model(cls, data, [cls.__name__])

    def to_dict(self) -> dict[str, Any]:
        """Encode as a JSON-compatible dict; unset optional fields are omitted."""
        return _encode(self)


_hints: dict[type, dict[str, Any]] = {}
_specs: dict[type, "_ModelSpec"] = {}
_decoders: dict[type, Any] = {}
_encoders: dict[type, Any] = {}
_building: set[type] = set()
_spec_lock = threading.RLock()
_PRIMITIVE_TYPES = frozenset((str, int, float, bool, type(None)))
_NUMBER_TYPES = frozenset((float, int))
_MISSING = object()

_ANY = 0
_BOOL = 1
_INT = 2
_FLOAT = 3
_STR = 4
_UNION = 5
_LITERAL = 6
_LIST = 7
_DICT = 8
_MODEL = 9
_UNSUPPORTED = 10


class _ModelSpec:
    __slots__ = ("decode_fields", "encode_fields", "names", "decode", "encode")

    def __init__(self, decode_fields: tuple[Any, ...], encode_fields: tuple[Any, ...],
                 names: frozenset[str]) -> None:
        self.decode_fields = decode_fields
        self.encode_fields = encode_fields
        self.names = names
        self.decode = None
        self.encode = None


def _type_hints(cls: type) -> dict[str, Any]:
    if cls not in _hints:
        _hints[cls] = typing.get_type_hints(cls)
    return _hints[cls]


def _compile_type(tp: Any) -> Any:
    if tp is Any:
        return _ANY
    origin = typing.get_origin(tp)
    if origin in (Union, types.UnionType):
        return _compile_union(typing.get_args(tp))
    if origin is Literal:
        values = typing.get_args(tp)
        return (_LITERAL, values, list(values))
    if origin is list:
        (item,) = typing.get_args(tp)
        return (_LIST, _compile_type(item), item is float)
    if origin is dict:
        _, item = typing.get_args(tp)
        return (_DICT, _compile_type(item))
    if isinstance(tp, type) and issubclass(tp, Model):
        return (_MODEL, tp)
    if tp is bool:
        return _BOOL
    if tp is int:
        return _INT
    if tp is float:
        return _FLOAT
    if tp is str:
        return _STR
    return (_UNSUPPORTED, tp)


def _compile_union(options: tuple[Any, ...]) -> Any:
    has_none = type(None) in options
    concrete = tuple(option for option in options if option is not type(None))
    single = _compile_type(concrete[0]) if len(concrete) == 1 else None
    dispatch: dict[Any, type[Model]] = {}
    names = []
    for option in concrete:
        names.append(getattr(option, "__name__", option))
        if isinstance(option, type) and issubclass(option, Model):
            kind = _type_hints(option).get("kind")
            if kind is not None:
                for value in typing.get_args(kind):
                    dispatch.setdefault(value, option)
    return (_UNION, has_none, single, dispatch, names)


def _build_decoder(cls: type[Model], spec: "_ModelSpec") -> Any:
    complex_specs = []
    decoders = []

    def assignment(field_spec: Any, indent: str, key: str) -> list[str]:
        if type(field_spec) is int:
            lines = []
            if field_spec == _STR:
                lines.append(f"{indent}if not isinstance(raw, str):")
                lines.append(f"{indent}    raise ValueError(f\"{{_format(path, {key})}}: expected a string\")")
            elif field_spec == _INT:
                lines.append(f"{indent}if isinstance(raw, bool) or not isinstance(raw, int):")
                lines.append(f"{indent}    raise ValueError(f\"{{_format(path, {key})}}: expected an integer\")")
            elif field_spec == _BOOL:
                lines.append(f"{indent}if not isinstance(raw, bool):")
                lines.append(f"{indent}    raise ValueError(f\"{{_format(path, {key})}}: expected a boolean\")")
            elif field_spec == _FLOAT:
                lines.append(f"{indent}if isinstance(raw, bool) or not isinstance(raw, (int, float)):")
                lines.append(f"{indent}    raise ValueError(f\"{{_format(path, {key})}}: expected a number\")")
            lines.append(f"{indent}values[{key}] = raw")
            return lines
        if field_spec[0] == _UNION and field_spec[2] is not None:
            if not field_spec[1]:
                return assignment(field_spec[2], indent, key)
            lines = [f"{indent}if raw is None:", f"{indent}    values[{key}] = None", f"{indent}else:"]
            lines.extend(assignment(field_spec[2], indent + "    ", key))
            return lines
        if field_spec[0] == _MODEL:
            child = field_spec[1]
            decoder = _decoders.get(child)
            if decoder is None and child not in _building:
                _model_spec(child)
                decoder = _decoders.get(child)
            if decoder is not None:
                index = len(decoders)
                decoders.append(decoder)
                return [f"{indent}path.append({key})",
                        f"{indent}values[{key}] = _decoders[{index}](raw, path)",
                        f"{indent}path.pop()"]
        index = len(complex_specs)
        complex_specs.append(field_spec)
        return [f"{indent}values[{key}] = _decode(_fspecs[{index}], raw, path, {key})"]

    fields = []
    for name, field_spec, required in spec.decode_fields:
        key = repr(name)
        lines = [f"raw = data.get({key}, _MISSING)"]
        if required:
            lines.append("if raw is _MISSING:")
            lines.append(f"    raise ValueError(f'{{_format(path)}}: missing required field {name}')")
            lines.extend(assignment(field_spec, "", key))
        else:
            lines.append("if raw is not _MISSING:")
            lines.extend(assignment(field_spec, "    ", key))
        fields.extend("    " + line for line in lines)
    source = [
        "def decode(data, path, _spec=_spec, _fspecs=_fspecs, _decoders=_decoders,",
        "           _MISSING=_MISSING, _format=_format, _decode=_decode, _cls=_cls):",
        "    if not isinstance(data, dict):",
        "        raise ValueError(f\"{_format(path)}: expected an object\")",
        "    if not _spec.names.issuperset(data):",
        "        unknown = sorted(set(data) - _spec.names)",
        "        raise ValueError(f\"{_format(path)}: unknown field(s) {', '.join(unknown)}\")",
        "    values = {}",
        *fields,
        "    model = _cls(**values)",
        "    model._present_fields = frozenset(values)",
        "    return model",
    ]
    namespace = {
        "_spec": spec,
        "_fspecs": tuple(complex_specs),
        "_decoders": tuple(decoders),
        "_MISSING": _MISSING,
        "_format": _format_path,
        "_decode": _decode_spec,
        "_cls": cls,
    }
    exec("\n".join(source), namespace)
    return namespace["decode"]


def _field_spec(spec: "_ModelSpec", name: str) -> Any:
    for field_name, field_spec, _ in spec.decode_fields:
        if field_name == name:
            return field_spec
    raise KeyError(name)


def _build_encoder(cls: type[Model], spec: "_ModelSpec") -> Any:
    classes = []
    encoders = []

    def needs_special(field_spec: Any) -> bool:
        if type(field_spec) is int:
            return False
        kind = field_spec[0]
        if kind == _MODEL:
            return True
        if kind == _UNION and field_spec[2] is not None:
            return needs_special(field_spec[2])
        if kind in (_LIST, _DICT):
            return needs_special(field_spec[1])
        return False

    def expression(field_spec: Any, expr: str) -> str:
        if type(field_spec) is int:
            return f"({expr} if type({expr}) in _PRIMITIVES else _encode({expr}))"
        kind = field_spec[0]
        if kind == _LITERAL:
            return f"({expr} if type({expr}) in _PRIMITIVES else _encode({expr}))"
        if kind == _MODEL:
            child = field_spec[1]
            encoder = _encoders.get(child)
            if encoder is None and child not in _building:
                _model_spec(child)
                encoder = _encoders.get(child)
            index = len(classes)
            classes.append(child)
            if encoder is not None:
                encoder_index = len(encoders)
                encoders.append(encoder)
                return (f"(_encoders[{encoder_index}]({expr}) "
                        f"if type({expr}) is _classes[{index}] else _encode({expr}))")
            return (f"(_model_spec(_classes[{index}]).encode({expr}) "
                    f"if type({expr}) is _classes[{index}] else _encode({expr}))")
        if kind == _UNION and field_spec[2] is not None:
            inner = expression(field_spec[2], expr)
            if field_spec[1]:
                return f"(None if {expr} is None else {inner})"
            return inner
        if kind == _LIST:
            item_spec = field_spec[1]
            inner = expression(item_spec, "value")
            items = f"[{inner} for value in {expr}]"
            if not needs_special(item_spec):
                fast = f"(not {expr} or set(map(type, {expr})).issubset(_PRIMITIVES))"
                items = f"(list({expr}) if type({expr}) is list and {fast} else {items})"
            return f"({items} if type({expr}) is list else _encode({expr}))"
        if kind == _DICT:
            item_spec = field_spec[1]
            inner = expression(item_spec, "value")
            items = f"{{key: {inner} for key, value in {expr}.items()}}"
            if not needs_special(item_spec):
                fast = f"(not {expr} or set(map(type, {expr}.values())).issubset(_PRIMITIVES))"
                items = f"(dict({expr}) if type({expr}) is dict and {fast} else {items})"
            return f"({items} if type({expr}) is dict else _encode({expr}))"
        return f"_encode({expr})"

    lines = []
    for name, required in spec.encode_fields:
        key = repr(name)
        access = f"value.{name}" if name.isidentifier() and not keyword.iskeyword(name) else f"getattr(value, {key})"
        lines.append(f"item = {access}")
        value_expr = expression(_field_spec(spec, name), "item")
        if required:
            lines.append(f"out[{key}] = {value_expr}")
        else:
            lines.append(f"if item is not None or {key} in present:")
            lines.append(f"    out[{key}] = {value_expr}")
    source = [
        "def encode(value, _PRIMITIVES=_PRIMITIVES, _encode=_encode,",
        "           _model_spec=_model_spec, _classes=_classes, _encoders=_encoders):",
        "    present = getattr(value, '_present_fields', ())",
        "    out = {}",
        *["    " + line for line in lines],
        "    return out",
    ]
    namespace = {
        "_PRIMITIVES": _PRIMITIVE_TYPES,
        "_encode": _encode,
        "_model_spec": _model_spec,
        "_classes": tuple(classes),
        "_encoders": tuple(encoders),
    }
    exec("\n".join(source), namespace)
    return namespace["encode"]


def _model_spec(cls: type[Model]) -> _ModelSpec:
    spec = _specs.get(cls)
    if spec is not None:
        return spec
    with _spec_lock:
        spec = _specs.get(cls)
        if spec is not None:
            return spec
        hints = _type_hints(cls)
        decode_fields = []
        encode_fields = []
        names = []
        for field in dataclasses.fields(cls):
            name = field.name
            required = field.default is dataclasses.MISSING
            decode_fields.append((name, _compile_type(hints[name]), required))
            encode_fields.append((name, required))
            names.append(name)
        spec = _ModelSpec(tuple(decode_fields), tuple(encode_fields), frozenset(names))
        _building.add(cls)
        try:
            spec.decode = _build_decoder(cls, spec)
            spec.encode = _build_encoder(cls, spec)
        finally:
            _building.discard(cls)
        _decoders[cls] = spec.decode
        _encoders[cls] = spec.encode
        _specs[cls] = spec
        return spec


def _format_path(path: list[Any], token: Any = _MISSING) -> str:
    parts = [path[0]]
    for item in path[1:]:
        if type(item) is int:
            parts.append(f"[{item}]")
        else:
            parts.append(".")
            parts.append(item)
    if token is not _MISSING:
        if type(token) is int:
            parts.append(f"[{token}]")
        else:
            parts.append(".")
            parts.append(token)
    return "".join(parts)


def _encode(value: Any) -> Any:
    if type(value) in _PRIMITIVE_TYPES:
        return value
    if type(value) is Credential:
        return REDACTED
    if isinstance(value, Model):
        return _model_spec(type(value)).encode(value)
    if isinstance(value, dict):
        if not value or set(map(type, value.values())).issubset(_PRIMITIVE_TYPES):
            return dict(value)
        out = {}
        for key, item in value.items():
            out[key] = item if type(item) in _PRIMITIVE_TYPES else _encode(item)
        return out
    if type(value) is list:
        if not value or set(map(type, value)).issubset(_PRIMITIVE_TYPES):
            return list(value)
        return [item if type(item) in _PRIMITIVE_TYPES else _encode(item) for item in value]
    if isinstance(value, (list, tuple)):
        return [item if type(item) in _PRIMITIVE_TYPES else _encode(item) for item in value]
    if isinstance(value, Credential):
        return REDACTED
    return value


def _decode(tp: Any, data: Any, path: Any) -> Any:
    return _decode_spec(_compile_type(tp), data, path if type(path) is list else [path], _MISSING)


def _decode_spec(spec: Any, data: Any, path: list[Any], token: Any) -> Any:
    if type(spec) is int:
        if spec == _ANY:
            return data
        if spec == _BOOL:
            if not isinstance(data, bool):
                raise ValueError(f"{_format_path(path, token)}: expected a boolean")
            return data
        if spec == _INT:
            if isinstance(data, bool) or not isinstance(data, int):
                raise ValueError(f"{_format_path(path, token)}: expected an integer")
            return data
        if spec == _FLOAT:
            if isinstance(data, bool) or not isinstance(data, (int, float)):
                raise ValueError(
                    f"{_format_path(path, token)}: expected a number")
            return data
        if not isinstance(data, str):
            raise ValueError(f"{_format_path(path, token)}: expected a string")
        return data
    kind = spec[0]
    if kind == _UNION:
        has_none, single, dispatch, names = spec[1], spec[2], spec[3], spec[4]
        if data is None and has_none:
            return None
        if single is not None:
            return _decode_spec(single, data, path, token)
        if isinstance(data, dict):
            try:
                option = dispatch.get(data.get("kind"), _MISSING)
            except TypeError:
                option = _MISSING
            if option is not _MISSING:
                path.append(token)
                decoder = _decoders.get(option)
                model = decoder(data, path) if decoder is not None else _decode_model(option, data, path)
                path.pop()
                return model
        raise ValueError(f"{_format_path(path, token)}: value matches none of {names}")
    if kind == _LIST:
        if not isinstance(data, list):
            raise ValueError(f"{_format_path(path, token)}: expected an array")
        item_spec = spec[1]
        if spec[2] and (not data or set(map(type, data)).issubset(_NUMBER_TYPES)):
            return list(data)
        path.append(token)
        if type(item_spec) is int:
            if item_spec != _ANY:
                for index, value in enumerate(data):
                    if item_spec == _STR:
                        if not isinstance(value, str):
                            raise ValueError(f"{_format_path(path, index)}: expected a string")
                    elif item_spec == _INT:
                        if isinstance(value, bool) or not isinstance(value, int):
                            raise ValueError(f"{_format_path(path, index)}: expected an integer")
                    elif item_spec == _BOOL:
                        if not isinstance(value, bool):
                            raise ValueError(f"{_format_path(path, index)}: expected a boolean")
                    elif isinstance(value, bool) or not isinstance(value, (int, float)):
                        raise ValueError(f"{_format_path(path, index)}: expected a number")
            path.pop()
            return list(data)
        if type(item_spec) is not int and item_spec[0] == _MODEL:
            decoder = _decoders.get(item_spec[1])
            if decoder is not None:
                values = []
                append = values.append
                for index, value in enumerate(data):
                    path.append(index)
                    append(decoder(value, path))
                    path.pop()
                path.pop()
                return values
        values = []
        append = values.append
        for index, value in enumerate(data):
            append(_decode_spec(item_spec, value, path, index))
        path.pop()
        return values
    if kind == _DICT:
        if not isinstance(data, dict):
            raise ValueError(f"{_format_path(path, token)}: expected an object")
        item_spec = spec[1]
        path.append(token)
        if type(item_spec) is int:
            if item_spec != _ANY:
                for key, value in data.items():
                    item_token = key if type(key) is str else str(key)
                    if item_spec == _STR:
                        if not isinstance(value, str):
                            raise ValueError(f"{_format_path(path, item_token)}: expected a string")
                    elif item_spec == _INT:
                        if isinstance(value, bool) or not isinstance(value, int):
                            raise ValueError(f"{_format_path(path, item_token)}: expected an integer")
                    elif item_spec == _BOOL:
                        if not isinstance(value, bool):
                            raise ValueError(f"{_format_path(path, item_token)}: expected a boolean")
                    elif isinstance(value, bool) or not isinstance(value, (int, float)):
                        raise ValueError(f"{_format_path(path, item_token)}: expected a number")
            path.pop()
            return dict(data)
        if type(item_spec) is not int and item_spec[0] == _MODEL:
            decoder = _decoders.get(item_spec[1])
            if decoder is not None:
                values = {}
                for key, value in data.items():
                    path.append(key if type(key) is str else str(key))
                    values[key] = decoder(value, path)
                    path.pop()
                path.pop()
                return values
        values = {}
        for key, value in data.items():
            values[key] = _decode_spec(item_spec, value, path, key if type(key) is str else str(key))
        path.pop()
        return values
    if kind == _MODEL:
        path.append(token)
        model = _decode_model(spec[1], data, path)
        path.pop()
        return model
    if kind == _LITERAL:
        if data not in spec[1]:
            raise ValueError(f"{_format_path(path, token)}: expected one of {spec[2]}, got {data!r}")
        return data
    raise TypeError(f"{_format_path(path, token)}: unsupported annotation {spec[1]!r}")


def _decode_model(cls: type[Model], data: Any, path: list[Any]) -> Model:
    return _model_spec(cls).decode(data, path)
