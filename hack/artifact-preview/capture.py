#!/usr/bin/env python3
import argparse
import json
from pathlib import Path
from urllib.parse import parse_qsl, unquote, urlsplit



def comparable_name(name):
    return ''.join(char for char in name.casefold() if char.isalnum())


def unique_match(values, name, context):
    matches = [value for value in values if comparable_name(value) == comparable_name(name)]
    if len(matches) != 1:
        raise ValueError(f'{context}: expected one schema name for {name!r}, found {matches}')
    return matches[0]


class LocalPaths:
    ENGINE_FIELDS = {'WorkspaceSDK': {'generate': 'Generator'},
                     'Generator': {'stale': 'Check'}}

    def __init__(self, metadata, sdk_modules=()):
        self.definitions = {d['identifier']: d for d in metadata['dimensionDefinitions']}
        self.modules = {module['name']: module for module in metadata.get('modules', [])}
        self.sdk_modules = set(sdk_modules)
        self.types = [t['name'] for t in metadata['types']] if 'types' in metadata else None
        self.projections = {}
        for path in metadata['pathDefinitions']:
            key = (path['moduleName'], tuple(self.fields(path)), frozenset(self.dimensions(path)))
            typ = self.type_name(path)
            if self.projections.setdefault(key, typ) != typ:
                raise ValueError(f'Ambiguous artifact projection at {key}')

    def dimensions(self, path):
        return [d for d in path['dimensions'] if d.startswith('/') or
                self.definitions.get(d, {}).get('kind') == 'COLLECTION']

    def type_name(self, path):
        if self.types is not None:
            scheme = urlsplit(path['uri']).scheme.removeprefix('dag+')
            return unique_match(self.types, scheme, 'Artifact type')
        types = [d[5:] for d in path['dimensions'] if d.startswith('type:')]
        if len(types) != 1:
            raise ValueError(f'Expected one artifact type: {path}')
        return types[0]

    def fields(self, path):
        if self.types is not None:
            return source_path(path)
        pairs = parse_qsl(urlsplit(path['uri']).query, keep_blank_values=True)
        if len(pairs) != 1:
            raise ValueError(f'Expected one field path: {path}')
        return pairs[0][1].split('/') if pairs[0][1] else []

    def resolve_projection(self, path):
        module = path['moduleName']
        fields = self.fields(path)
        offset = int(bool(fields) and comparable_name(fields[0]) == comparable_name(module))
        relative = fields[offset:]
        if path.get('loadError'):
            return relative, []
        pending = set(self.dimensions(path))
        mod = self.modules.get(module, {})
        objects = {obj['asObject']['name']: obj['asObject']
                   for obj in mod.get('objects', []) if obj.get('asObject')}
        if module in self.sdk_modules and relative[:1] == ['generate'] and not pending:
            current = 'WorkspaceSDK'
        else:
            current = unique_match(objects, module, f'Module {module}')
        active, local, collections = [], [], []
        for index in range(len(relative) + 1):
            # Older schemas identify a boundary by field path, newer schemas by type.
            legacy = '/' + '/'.join([module, *relative[:index]])
            dimension = legacy if legacy in pending else current
            while dimension in pending:
                definition = self.definitions[dimension]
                collection_type = definition.get('collectionType') or dimension
                if current != collection_type:
                    raise ValueError(f'{fields}: expected collection {collection_type}, found {current}')
                collections.append({'Fields': local, 'Type': current, 'ItemType': definition['itemType']})
                for name in ('keyName', 'keyDescription'):
                    if name in definition:
                        collections[-1][name[0].upper() + name[1:]] = definition[name]
                active.append(dimension)
                pending.remove(dimension)
                local = []
                current = dimension = definition['itemType']
            if index == len(relative):
                break
            prefix = tuple(fields[:offset + index])
            current = self.projections.get((module, prefix, frozenset(active)), current)
            if current in self.ENGINE_FIELDS:
                candidates = self.ENGINE_FIELDS[current]
            else:
                if current not in objects:
                    raise ValueError(f'{module}/{"/".join(relative[:index])}: no object metadata for {current}')
                obj = objects[current]
                candidates = {f['name']: ((f.get('typeDef') or f.get('returnType') or {})
                                           .get('asObject') or {}).get('name')
                              for f in (obj.get('fields') or []) + (obj.get('functions') or [])}
            name = unique_match(candidates, relative[index], f'Object {current}')
            local.append(name)
            current = candidates[name]
        if pending:
            raise ValueError(f'Unresolved collection boundaries {pending} for {fields}')
        return local, collections


def format_entries(entries, output_format):
    if output_format == 'cli':
        return entries
    if output_format != 'flattening':
        raise ValueError(f'Unknown output format: {output_format}')
    return [
        {
            'module': entry['Module'],
            'type': entry['Type'],
            'localPath': list(entry['LocalPath']),
            'collections': [
                {'fields': list(collection['Fields']),
                 'type': collection['Type'],
                 'itemType': collection['ItemType'],
                 **({'keyName': collection['KeyName']} if 'KeyName' in collection else {}),
                 **({'keyDescription': collection['KeyDescription']}
                    if 'KeyDescription' in collection else {})}
                for collection in entry['Collections']
            ],
            'items': [list(item['Keys']) for item in entry['Items']],
        }
        for entry in entries
    ]


def decode_rows(payload):
    return json.loads(payload) if isinstance(payload, str) else payload


def dimension_key_pair(coordinate):
    if not isinstance(coordinate, dict):
        raise ValueError('Expected a dimension key object.')
    values = []
    for public, native in [('dimension', 'Dimension'), ('key', 'Key')]:
        names = [name for name in (public, native) if name in coordinate]
        if not names:
            raise ValueError(f'Dimension key is missing {public}.')
        value = coordinate[names[0]]
        if any(coordinate[name] != value for name in names):
            raise ValueError(f'Conflicting dimension key fields: {public}, {native}.')
        if not isinstance(value, str):
            raise ValueError(f'Dimension key {public} must be a string.')
        values.append(value)
    return tuple(values)


def source_path(row):
    if 'path' in row:
        return list(row['path'])
    address = urlsplit(row['uri'])
    path = (address.netloc + address.path).strip('/')
    if not path and address.query:
        raise ValueError('Expected an explicit source path or a path-form URI.')
    return [unquote(segment) for segment in path.split('/')] if path else []


def capture_entries(metadata, listing, sdk_modules=(), selected_types=None):
    paths = (decode_rows(metadata['__listing']) if '__listing' in metadata
             else metadata['pathDefinitions'])
    collection_ids = {d['identifier'] for d in metadata['dimensionDefinitions']
                      if d['kind'] == 'COLLECTION'}
    modern = any(not identifier.startswith('/') for identifier in collection_ids)
    public_capture = 'types' in metadata and 'modules' in metadata and '__listing' not in metadata
    plain_paths = [p for p in paths if p.get('projection') is None]
    if modern and plain_paths and not public_capture:
        raise ValueError('Modern collection IDs require schema projection metadata; '
                         'include pathDefinitions, types, and modules in the schema capture.')
    local_paths = LocalPaths(dict(metadata, pathDefinitions=plain_paths), sdk_modules) if plain_paths else None
    definitions = {d['identifier']: d for d in metadata['dimensionDefinitions']}
    aliases = {d['name']: d['identifier'] for d in definitions.values() if d['kind'] == 'COLLECTION'}
    entries = []
    by_path = {}
    schemes = {}
    for path in paths:
        projection = path.get('projection')
        if projection is not None:
            typ = projection['type']
            module = projection['module']
            fields = source_path(path)
            local_path = list(projection['localPath'] or [])
            collections = []
            for collection in projection.get('collections') or []:
                copied = dict(collection)
                copied['Fields'] = list(collection.get('Fields') or [])
                collections.append(copied)
            dimensions = [collection['Type'] for collection in collections]
        else:
            typ = local_paths.type_name(path)
            module = path['moduleName']
            fields = local_paths.fields(path)
            local_path, collections = local_paths.resolve_projection(path)
            dimensions = ([collection['Type'] for collection in collections] if public_capture
                          else local_paths.dimensions(path))
        address = urlsplit(path['uri'])
        schemes[address.scheme] = typ
        entry = {'Module': module, 'Path': fields, 'Type': typ,
                 'Collections': collections, 'LocalPath': local_path,
                 'Description': path.get('description', ''),
                 'Items': []}
        key = (module, tuple(fields), typ, frozenset(dimensions))
        if key in by_path:
            raise ValueError(f'Duplicate schema path: {key}')
        by_path[key] = (entry, dimensions)
        entries.append(entry)
    # Public coordinates include the field route when several fields return the
    # same collection type in one scope. Replay takes the original item keys.
    routes = {}
    if public_capture:
        for entry in entries:
            parent = None
            for collection in entry['Collections']:
                typ = collection['Type']
                routes.setdefault((entry['Module'], parent, typ), set()).add(tuple(collection['Fields']))
                parent = typ
    for item in listing:
        address = urlsplit(item['uri'])
        if address.fragment:
            raise ValueError('This preview requires a v2 capture. Use Dagger CLI v1.0.0-beta.31.')
        typ = schemes[address.scheme]
        coordinates = {}
        if 'dimensionKeys' in item or 'coordinates' in item:
            raw_coordinates = item.get('dimensionKeys', item.get('coordinates', []))
            if not isinstance(raw_coordinates, list):
                raise ValueError('Expected a dimension key array.')
            pairs = [pair for pair in map(dimension_key_pair, raw_coordinates)
                     if pair[0] in collection_ids]
        else:
            if modern:
                raise ValueError('Modern listing rows require dimensionKeys or coordinates.')
            pairs = [(aliases[name], value)
                     for name, value in parse_qsl(address.query, keep_blank_values=True)
                     if name in aliases]
        for identifier, value in pairs:
            if identifier in coordinates:
                raise ValueError(f'Repeated collection coordinate: {item["uri"]}')
            coordinates[identifier] = value
        key = (item['moduleName'], tuple(source_path(item)), typ, frozenset(coordinates))
        entry, dimensions = by_path[key]
        description = item.get('description', '')
        if entry['Description'] and entry['Description'] != description:
            raise ValueError(f'Field description varies by item: {key}')
        entry['Description'] = description
        if selected_types is None or typ in selected_types:
            keys = []
            parent = None
            for identifier, collection in zip(dimensions, entry['Collections']):
                dimension = collection['Type']
                value = coordinates[identifier]
                scope = (entry['Module'], parent, dimension)
                if len(routes.get(scope, ())) > 1 and collection['Fields']:
                    prefix = '.'.join(collection['Fields']) + '.'
                    if not value.startswith(prefix):
                        raise ValueError(f'Expected key {value!r} to start with route {prefix!r}.')
                    value = value[len(prefix):]
                keys.append(value)
                parent = dimension
            entry['Items'].append({'Keys': keys, 'Description': description})
    return entries


def main():
    parser = argparse.ArgumentParser(description='Convert saved workspace metadata to CLI replay or native flattening input.')
    parser.add_argument('--schema', type=Path, required=True)
    parser.add_argument('--listing', type=Path, required=True)
    parser.add_argument('--output', type=Path, required=True)
    parser.add_argument('--format', choices=('cli', 'flattening'), default='cli',
                        help='Output format. The default is CLI replay.')
    parser.add_argument('--sdk-module', action='append', default=[],
                        help='Installed SDK provider module with WorkspaceSDK.generate. Repeat as needed.')
    parser.add_argument('--types', nargs='+', help='Keep items of these types. Retain all schema paths.')
    args = parser.parse_args()
    metadata = json.loads(args.schema.read_text())['currentWorkspace']['artifacts']
    artifacts = json.loads(args.listing.read_text())['currentWorkspace']['artifacts']
    payload = artifacts['items'] if 'items' in artifacts else artifacts['__listing']
    entries = capture_entries(metadata, decode_rows(payload), args.sdk_module, args.types)
    args.output.write_text(json.dumps(format_entries(entries, args.format), separators=(',', ':')) + '\n')
    print(f'{len(entries)} schema paths; {sum(len(e["Items"]) for e in entries)} items')


if __name__ == '__main__':
    main()
