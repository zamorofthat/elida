"""Inspect the isolated replay interpreter before launching either benchmark."""
from importlib.metadata import PackageNotFoundError, version
from importlib.util import find_spec


def main():
    # The compatibility shim can mask an installed upstream distribution.
    try:
        version("orjson")
    except PackageNotFoundError:
        pass
    else:
        raise SystemExit("unsafe orjson distribution installed")

    import meteorjson
    import orjson

    if orjson is not meteorjson:
        raise SystemExit("orjson imports must resolve to meteorjson")
    print(version("aiperf"))
    print(find_spec("elida_replay").submodule_search_locations[0])


if __name__ == "__main__":
    main()
