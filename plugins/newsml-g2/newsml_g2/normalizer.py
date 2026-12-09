"""Map NewsML-G2 items without changing the submitted record identity."""
from __future__ import annotations

import json
import re
from datetime import datetime, timezone
from pathlib import Path
from xml.etree.ElementTree import ParseError, TreeBuilder

from defusedxml.ElementTree import DefusedXMLParser
from defusedxml.common import DefusedXmlException
from quivr_plugin import (
    BlobContent, ExtensionEntry, Invocation, ManifestContent, NormalizerResponse,
    Part, Plugin, ResponseWarning, TerminalError, TextContent,
)

NAR = 'http://iptc.org/std/nar/2006-10-01/'
XML_LANG = '{http://www.w3.org/XML/1998/namespace}lang'
MAX_NODES = 10000
MAX_DEPTH = 64
MAX_TEXT_PARTS = 64
MAX_REMOTE_CONTENTS = 16
MAX_REMOTE_CONTENTS_BYTES = 4096
MAX_REMOTE_HREF_CHARS = 2048
MAX_REMOTE_ATTR_CHARS = 256
MAX_EDITORIAL_NOTES = 32
MAX_EDITORIAL_NOTE_CHARS = 2048
MAX_EDITORIAL_NOTES_BYTES = 4096
MAX_EXTENSIONS_BYTES = 65536
# Three owned namespaces plus shared metadata fit below the engine budget.
MAX_NAMESPACE_BYTES = 12 * 1024
MAX_COMMON_BYTES = 24 * 1024
MAX_CONTEXT_BYTES = 256
# common_metadata.persons bounds (Plugin API 0.25).
MAX_PERSONS = 32
MAX_PERSON_CHARS = 256
_UNSAFE_HREF_SCHEMES = ('javascript:', 'vbscript:', 'data:', 'file:')
_QUARANTINE_ROLE_SUBSTRINGS = (
    'comment',
    'ednote',
    'advisory',
    'routing',
    'transmission',
    'usage',
    'restriction',
    'instruction',
    'credit',
)
_CAPTION_EXACT_ROLES = frozenset({'caption', 'captioncontentdescription', 'contentdescription'})
_CAPTION_TIER3_ROLES = frozenset({'summary', 'abstract', 'short'})
_IPTC_TOP_LEVEL_TOPICS = {
    '01': 'arts, culture, entertainment and media',
    '02': 'crime, law and justice',
    '03': 'disaster, accident and emergency incident',
    '04': 'economy, business and finance',
    '05': 'education',
    '06': 'environment',
    '07': 'health',
    '08': 'human interest',
    '09': 'labour',
    '10': 'lifestyle and leisure',
    '11': 'politics',
    '12': 'religion',
    '13': 'science and technology',
    '14': 'society',
    '15': 'sport',
    '16': 'conflict, war and peace',
    '17': 'weather',
}
_IPTC_CODE_RE = re.compile(r'(0[1-9]|1[0-7])(?:\d{6})?')
_HYPHEN_RE = re.compile(r'-+')
_PATH_TOKEN_RE = re.compile(r'(?:\{[^{}]+\})?[A-Za-z_][A-Za-z0-9_.-]*')
plugin = Plugin(
    Path(__file__).resolve().parent.parent / 'quivr-plugin.yaml',
    engine_checks_normalizer_parts=True,
    normalizer_response_limit_error=TerminalError(
        'manifest_too_large', 'Normalized output exceeds the declared response byte limit',
    ),
)


def _tag(name):
    return f'{{{NAR}}}{name}'


class _BoundedTreeBuilder(TreeBuilder):
    def __init__(self):
        super().__init__()
        self.depth = 0
        self.nodes = 0

    def start(self, tag, attrs):
        self.depth += 1
        self.nodes += 1
        if self.depth > MAX_DEPTH or self.nodes > MAX_NODES:
            raise TerminalError('xml_too_complex', 'XML exceeds 64 levels or 10000 elements')
        return super().start(tag, attrs)

    def end(self, tag):
        self.depth -= 1
        return super().end(tag)


def _parse(data):
    """Bound the tree during parsing and retain defusedxml's DTD and entity checks."""
    parser = DefusedXMLParser(target=_BoundedTreeBuilder(), forbid_dtd=True,
                              forbid_entities=True, forbid_external=True)
    try:
        parser.feed(data)
        return parser.close()
    except DefusedXmlException as exc:
        raise TerminalError('unsafe_xml', 'DTDs and XML entities are forbidden') from exc
    except ParseError as exc:
        raise TerminalError('invalid_xml', 'The source is not well-formed XML') from exc


def _tree(element):
    """Expanded names avoid collisions; text/tail preserve mixed content order."""
    result = {'name': element.tag}
    if element.attrib:
        result['attributes'] = dict(element.attrib)
    if element.text is not None:
        result['text'] = element.text
    if element.tail is not None:
        result['tail'] = element.tail
    if len(element):
        result['children'] = [_tree(child) for child in element]
    return result


def _text(element):
    return ''.join(element.itertext()).strip()


def _local_name(token):
    token = token.strip().lower()
    idx = max(token.rfind(':'), token.rfind('/'), token.rfind('#'))
    return token[idx + 1:] if idx >= 0 else token


def _role_local_names(node):
    role = node.attrib.get('role', '').strip()
    roleuri = node.attrib.get('roleuri', '').strip()
    return [name for tok in (role.split() + roleuri.split()) if (name := _local_name(tok))]


def _is_broader_node(node):
    if node.tag == _tag('broader'):
        return True
    if node.tag == _tag('related'):
        rel = node.attrib.get('rel', '').strip()
        reluri = node.attrib.get('reluri', '').strip()
        return any(_local_name(tok) == 'broader' for tok in (rel.split() + reluri.split()))
    return False


def _collect_broader_names(element):
    names = []
    for child in element:
        if not _is_broader_node(child):
            continue
        for grandchild in child:
            if grandchild.tag == _tag('name'):
                if text := _text(grandchild):
                    names.append(text)
        names.extend(_collect_broader_names(child))
    return names


def _concept(element, *, include_broader=False):
    result = dict(element.attrib)
    names = [_text(child) for child in element.findall(_tag('name'))]
    if include_broader:
        broader_names = _collect_broader_names(element)
        if broader_names:
            names = list(dict.fromkeys([*(n for n in names if n), *broader_names]))
    if names:
        result['names'] = names
    value = (element.text or '').strip()
    if value:
        result['value'] = value
    return result


def _is_picture(item):
    for node in item.findall('itemMeta/itemClass', {'': NAR}):
        qcode = node.attrib.get('qcode', '').strip().lower()
        uri = node.attrib.get('uri', '').strip().lower()
        if qcode == 'ninat:picture' or uri.endswith('/ninature/picture'):
            return True
    return False


def _is_quarantined_description(node):
    return any(
        term in name
        for name in _role_local_names(node)
        for term in _QUARANTINE_ROLE_SUBSTRINGS
    )


def _is_context_node(node):
    if _is_quarantined_description(node):
        return False
    return any('context' in name for name in _role_local_names(node))


def _is_caption_node(node):
    if _is_quarantined_description(node) or _is_context_node(node):
        return False
    return any(
        name in _CAPTION_EXACT_ROLES or name.endswith('caption')
        for name in _role_local_names(node)
    )


def _select_captions(item, contexts, existing_keys=()):
    tier1, tier2, tier3, context_nodes = [], [], [], []
    for node in item.findall('contentMeta/description', {'': NAR}):
        text = _text(node)
        if not text:
            continue
        if _is_quarantined_description(node):
            continue
        names = _role_local_names(node)
        if _is_context_node(node):
            context_nodes.append((node, text))
        elif _is_caption_node(node):
            tier1.append((node, text))
        elif not node.attrib.get('role', '').strip() and not node.attrib.get('roleuri', '').strip():
            tier2.append((node, text))
        elif any(name in _CAPTION_TIER3_ROLES for name in names):
            tier3.append((node, text))
    chosen = tier1 or tier2 or tier3
    captions = []
    context_items = []
    seen = set(existing_keys)
    for node, text in chosen:
        key = ' '.join(text.split())
        if key in seen:
            continue
        seen.add(key)
        captions.append((text, contexts[node]))
    for node, text in context_nodes:
        key = ' '.join(text.split())
        if key in seen:
            continue
        seen.add(key)
        context_items.append((text, contexts[node]))
    return captions, context_items


def _editorial_notes(item):
    notes = []
    seen = set()
    byte_length = 2  # The enclosing JSON array brackets.
    for node in item.findall('contentMeta/description', {'': NAR}):
        if not _is_quarantined_description(node):
            continue
        text = _text(node)
        if not text:
            continue
        bounded_text = text[:MAX_EDITORIAL_NOTE_CHARS]
        key = ' '.join(bounded_text.split())
        if key in seen:
            continue
        element_bytes = _json_bytes(bounded_text)
        if byte_length + element_bytes + (1 if notes else 0) > MAX_EDITORIAL_NOTES_BYTES:
            break
        seen.add(key)
        notes.append(bounded_text)
        byte_length += element_bytes + (1 if len(notes) > 1 else 0)
        if len(notes) >= MAX_EDITORIAL_NOTES:
            break
    return notes


def _first_nonempty_text(item, path):
    for node in item.findall(path, {'': NAR}):
        if text := _text(node):
            return text
    return ''


def _iptc_topic_label(concept):
    qcode = concept.get('qcode', '').strip()
    if qcode:
        prefix, sep, code = qcode.partition(':')
        if sep and prefix.lower() in {'medtop', 'subj'}:
            match = _IPTC_CODE_RE.fullmatch(code)
            if match:
                return _IPTC_TOP_LEVEL_TOPICS[match.group(1)]
    uri = concept.get('uri', '').strip().lower()
    if uri and ('/mediatopic/' in uri or '/subjectcode/' in uri):
        code = _local_name(uri)
        match = _IPTC_CODE_RE.fullmatch(code)
        if match:
            return _IPTC_TOP_LEVEL_TOPICS[match.group(1)]
    return ''


def _dehyphenate_slug(value):
    return ' '.join(_HYPHEN_RE.sub(' ', value).split())


def _photo_orientation(remote_content):
    sized = [
        (entry['width'], entry['height'])
        for entry in remote_content
        if entry.get('width', 0) > 0 and entry.get('height', 0) > 0
    ]
    if not sized:
        return ''
    width, height = max(sized, key=lambda dims: dims[0] * dims[1])
    if width > height:
        return 'horizontal'
    if height > width:
        return 'vertical'
    return 'square'


def _photo_metadata_text(item, document, common):
    lines = []

    def add(label, value):
        if value:
            lines.append(f'{label}: {value}')

    add('Location', ', '.join(common.get('place', [])))
    add('Country', ', '.join(common.get('country', [])))
    captured = (
        (document.get('content_created') or '').strip()
        or common.get('published_at', '')
        or (document.get('first_created') or '').strip()
        or (document.get('version_created') or '').strip()
    )
    add('Captured', captured)
    add('Topics', ', '.join(common.get('subjects', [])))
    add('Keywords', ', '.join(common.get('tags', [])))

    creators = []
    for concept in document.get('creators', []):
        names = [n.strip()[:200] for n in concept.get('names', []) if n.strip()]
        if names:
            creators.extend(names)
        elif value := concept.get('value', '').strip()[:200]:
            creators.append(value)
        else:
            for attr in ('uri', 'qcode'):
                if raw := concept.get(attr, '').strip()[:200]:
                    creators.append(raw)
                    break
    if by := (document.get('by') or '').strip()[:200]:
        creators.append(by)
    add('Creator', ', '.join(list(dict.fromkeys(creators))[:20]))

    slugs = []
    for node in item.findall('contentMeta/slugline', {'': NAR}):
        if slug := _dehyphenate_slug(_text(node))[:200]:
            slugs.append(slug)
    add('Slug', ', '.join(list(dict.fromkeys(slugs))[:10]))

    add('Orientation', _photo_orientation(document.get('remote_content', [])))
    return '\n'.join(lines)


def _has_control_chars(value):
    return any(ord(ch) < 32 or ord(ch) == 127 for ch in value)


def _remote_content(node):
    entry = {}
    for attr in ('href', 'rendition', 'contenttype', 'residref'):
        raw = (node.attrib.get(attr) or '').strip()
        if not raw or _has_control_chars(raw):
            continue
        if attr == 'href':
            if raw.lower().startswith(_UNSAFE_HREF_SCHEMES) or len(raw) > MAX_REMOTE_HREF_CHARS:
                continue
        elif len(raw) > MAX_REMOTE_ATTR_CHARS:
            continue
        entry[attr] = raw
    for attr in ('width', 'height', 'size'):
        raw = (node.attrib.get(attr) or '').strip()
        if re.fullmatch(r'[0-9]{1,18}', raw):
            entry[attr] = int(raw)
    return entry


def _remote_contents(item):
    entries = []
    for node in item.findall('contentSet/remoteContent', {'': NAR}):
        if entry := _remote_content(node):
            if _json_bytes(entries + [entry]) > MAX_REMOTE_CONTENTS_BYTES:
                break
            entries.append(entry)
            if len(entries) >= MAX_REMOTE_CONTENTS:
                break
    return entries


def _metadata(item, language):
    result = {key: item.attrib[key] for key in ('guid', 'version') if key in item.attrib}
    if language:
        result['language'] = language
    for path, key in [('itemMeta/firstCreated', 'first_created'),
                      ('itemMeta/versionCreated', 'version_created'),
                      ('contentMeta/contentCreated', 'content_created'),
                      ('contentMeta/urgency', 'urgency')]:
        node = item.find(path, {'': NAR})
        if node is not None:
            if key == 'content_created':
                if text := _text(node):
                    result[key] = text
            else:
                result[key] = _text(node)
    for path, key in [('contentMeta/subheadline', 'subheadline'),
                      ('contentMeta/by', 'by'),
                      ('contentMeta/creditline', 'creditline')]:
        if text := _first_nonempty_text(item, path):
            result[key] = text
    for path, key in [('itemMeta/provider', 'provider'), ('itemMeta/signal', 'signals'),
                      ('contentMeta/infoSource', 'info_source'),
                      ('contentMeta/genre', 'genres'), ('contentMeta/subject', 'subjects'),
                      ('contentMeta/located', 'located'), ('contentMeta/creator', 'creators')]:
        values = [_concept(node, include_broader=(key == 'located'))
                  for node in item.findall(path, {'': NAR})]
        if values:
            result[key] = values
    keywords = [_text(node) for node in item.findall('contentMeta/keyword', {'': NAR})]
    if keywords:
        result['keywords'] = keywords
    editorial_notes = _editorial_notes(item)
    if editorial_notes:
        result['editorial_notes'] = editorial_notes
    roles = list(dict.fromkeys(node.attrib['role'] for node in item.iter() if 'role' in node.attrib))
    if roles:
        result['roles'] = roles
    remote_content = _remote_contents(item)
    if remote_content:
        result['remote_content'] = remote_content
    return result


def _is_person_subject(node):
    kind = node.attrib.get('type', '').strip().lower()
    return kind == 'cpnat:person' or kind.endswith('/cpnature/person')


def _depicted_persons(item):
    """Names of the cpnat:person subjects of a picture item, bounded like the shared contract."""
    persons = []
    for node in item.findall('contentMeta/subject', {'': NAR}):
        if not _is_person_subject(node):
            continue
        # One person, one name: the first non-empty name of the concept.
        name = next((text for child in node.findall(_tag('name')) if (text := _text(child))), '')
        if name := name[:MAX_PERSON_CHARS]:
            persons.append(name)
    return list(dict.fromkeys(persons))[:MAX_PERSONS]


def _common_metadata(item, document):
    """Bound the shared filter view; complete values remain in source metadata."""
    def bounded(value):
        return value.strip()[:200]

    def distinct(values):
        return list(dict.fromkeys(value for raw in values if (value := bounded(raw))))[:50]

    is_picture = _is_picture(item)
    result = {'source_type': 'photo' if is_picture else 'news_item'}
    # Depicted persons (Plugin API 0.25) come from the person subjects of a
    # picture only: a text item's subjects are people it mentions, not shows.
    if is_picture and (persons := _depicted_persons(item)):
        result['persons'] = persons
    if language := bounded(document.get('language', '')):
        result['language'] = language
    date_fields = ('content_created', 'first_created', 'version_created') if is_picture else ('first_created', 'version_created')
    for field in date_fields:
        if value := document.get(field):
            match = re.fullmatch(r'\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:[0-5]\d(\.\d{1,9})?(Z|[+-]([01]\d|2[0-3]):[0-5]\d)', value)
            if not match:
                continue
            try:
                date = datetime.fromisoformat(value.replace('Z', '+00:00'))
                utc = date.astimezone(timezone.utc).isoformat(timespec='seconds')
                # Keep the source's subsecond precision, including nanoseconds.
                result['published_at'] = utc.removesuffix('+00:00') + (match[1] or '') + 'Z'
                break
            except (ValueError, OverflowError):
                pass  # The original value remains in document and XML metadata.
    def identity(concept):
        candidates = [concept.get('uri', ''), concept.get('qcode', ''),
                      *concept.get('names', []), concept.get('value', '')]
        return next((value for raw in candidates if (value := bounded(raw))), '')
    if providers := document.get('provider'):
        if source := bounded(identity(providers[0])):
            result['source'] = source
    author_values = distinct([identity(value) for value in document.get('creators', [])])
    if not author_values and is_picture and (by := document.get('by')):
        author_values = distinct([by])
    if author_values:
        result['author'] = author_values
    if is_picture:
        subject_values = []
        for value in document.get('subjects', []):
            names = distinct(value.get('names', []))
            if names:
                subject_values.extend(names)
            elif label := _iptc_topic_label(value):
                subject_values.append(label)
            elif ident := identity(value):
                subject_values.append(ident)
        if values := distinct(subject_values):
            result['subjects'] = values
    else:
        values = [identity(value) for value in document.get('subjects', [])]
        if values := distinct(values):
            result['subjects'] = values
    if tags := document.get('keywords'):
        if values := distinct(tags):
            result['tags'] = values
    places, countries = [], []
    geo = item.findall('contentMeta/located', {'': NAR})
    geo += [node for node in item.findall('contentMeta/subject', {'': NAR})
            if node.attrib.get('type', '').endswith(':geoArea')]
    for located in geo:
        concept = _concept(located, include_broader=True)
        places.extend(distinct(concept.get('names', [])) or [identity(concept)])
        for node in located.iter():
            code = node.attrib.get('qcode', '').strip()
            prefix, sep, value = code.partition(':')
            if sep and prefix.lower() in {'iso3166-1a2', 'iso3166-1a3'} and value:
                countries.append(value)
    for values, field in [(places, 'place'), (countries, 'country')]:
        if values := distinct(values):
            result[field] = values
    return result


def _selected_headers(root, paths):
    result = {}
    for path in paths:
        # Tokenize expanded names without splitting slashes inside namespace URIs.
        names = _PATH_TOKEN_RE.findall(path)
        nodes = [root]
        for name in names:
            tag = name if name.startswith('{') else _tag(name)
            nodes = [child for parent in nodes for child in parent if child.tag == tag]
        result[path] = [_tree(node) for node in nodes]
    return {'paths': result}


def _extension(data):
    return ExtensionEntry(schema_version='1', data=data)


def _json_bytes(value):
    """Match Go encoding/json's UTF-8 size, including its default HTML escapes."""
    encoded = json.dumps(value, ensure_ascii=False, separators=(',', ':')).encode()
    return (len(encoded)
            + 5 * (encoded.count(b'&') + encoded.count(b'<') + encoded.count(b'>'))
            + 3 * (encoded.count(b'\xe2\x80\xa8') + encoded.count(b'\xe2\x80\xa9')))


def _member_bytes(key, value):
    return _json_bytes(key) + 1 + _json_bytes(value)


def _bound_fields(data, budget, *, marker=False):
    """Keep a deterministic prefix of fields; source_type is required metadata."""
    keys = list(data)
    sizes = {key: _member_bytes(key, value) for key, value in data.items()}
    total = 2 + sum(sizes.values()) + max(len(data) - 1, 0)  # Braces and commas.
    if total <= budget:
        return False
    if marker:
        marker_bytes = _member_bytes('truncated', True)
        if 'truncated' in data:
            total += marker_bytes - sizes['truncated']
        else:
            total += marker_bytes + (1 if data else 0)
        sizes['truncated'] = marker_bytes
        data['truncated'] = True
    for key in reversed(keys):
        if total <= budget:
            break
        if key != 'source_type':
            total -= sizes[key] + (1 if len(data) > 1 else 0)
            del data[key]
    return True


@plugin.normalizer
def normalize(invocation: Invocation) -> NormalizerResponse:
    source = invocation.request.input
    if source.size_bytes > invocation.configuration.get('max_input_bytes', 1048576):
        raise TerminalError('input_too_large', 'XML exceeds max_input_bytes; submit a smaller item')
    root = _parse(invocation.read_input())
    if root.tag == _tag('newsItem'):
        items = [root]
    elif root.tag == _tag('newsMessage'):
        items = root.findall('itemSet/newsItem', {'': NAR})
        if not items or len(items) != len(root.findall('itemSet/*', {'': NAR})):
            raise TerminalError('item_count', 'A message must contain one or more newsItems and no other item types')
    else:
        raise TerminalError('unsupported_document', 'Expected a NewsML-G2 namespaced newsItem or newsMessage')

    # xml:lang and dir inherit through all ancestors, including the message.
    contexts = {}
    def visit(node, inherited):
        context = inherited
        if XML_LANG in node.attrib or 'dir' in node.attrib:
            context = dict(inherited)
            if XML_LANG in node.attrib:
                context['language'] = node.attrib[XML_LANG]
            if 'dir' in node.attrib:
                context['dir'] = node.attrib['dir']
        contexts[node] = context
        for child in node:
            visit(child, context)
    visit(root, {})

    candidates = []
    languages = []
    title_found = False
    first_document = None
    first_common = None
    for index, item in enumerate(items, 1):
        item_candidates = []
        is_picture = _is_picture(item)
        # Keep bare/single-item keys stable; prefix multi-item keys by position.
        prefix = f'item-{index}-' if len(items) > 1 else ''
        names = {_tag(name): name for name in ('headline', 'slugline')}
        counts = dict.fromkeys(names.values(), 0)
        for node in item.findall('contentMeta/*', {'': NAR}):
            if node.tag not in names:
                continue
            name = names[node.tag]
            counts[name] += 1
            if text := _text(node):
                role = 'title' if name == 'headline' and not title_found else 'body'
                title_found = title_found or role == 'title'
                item_candidates.append((f'{prefix}{name}-{counts[name]}', role, text, contexts[node]))
        paragraph_candidates = []
        number = 0
        for inline in item.findall('contentSet/inlineXML', {'': NAR}):
            for node in inline.iter():
                if node.tag in {'p', '{http://www.w3.org/1999/xhtml}p',
                                '{http://iptc.org/std/NITF/2006-10-18/}p'} and (text := _text(node)):
                    number += 1
                    paragraph_candidates.append((f'{prefix}paragraph-{number}', 'body', text, contexts[node]))
        if number == 0 or is_picture:
            caption_role = 'caption' if is_picture else 'body'
            existing_keys = {' '.join(text.split()) for _, _, text, _ in item_candidates + paragraph_candidates}
            captions, context_items = _select_captions(item, contexts, existing_keys)
            for caption_number, (text, context) in enumerate(captions, 1):
                item_candidates.append((f'{prefix}caption-{caption_number}', caption_role, text, context))
            for context_number, (text, context) in enumerate(context_items, 1):
                item_candidates.append((f'{prefix}context-{context_number}', caption_role, text, context))
        item_candidates.extend(paragraph_candidates)
        language = contexts[item].get('language')
        if not language:
            language_node = item.find('contentMeta/language', {'': NAR})
            language = language_node.attrib.get('tag') if language_node is not None else None
        if not language:
            language = next((context.get('language') for _, _, _, context in item_candidates
                             if context.get('language')), None)
        if language:
            item_candidates = [
                (key, role, text, context if 'language' in context else {**context, 'language': language})
                for key, role, text, context in item_candidates
            ]
        if is_picture:
            item_document = _metadata(item, language)
            item_common = _common_metadata(item, item_document)
            if index == 1:
                first_document, first_common = item_document, item_common
            if metadata_text := _photo_metadata_text(item, item_document, item_common):
                meta_context = dict(contexts[item])
                if language:
                    meta_context['language'] = language
                item_candidates.append((f'{prefix}metadata-1', 'metadata', metadata_text, meta_context))
        languages.append(language)
        candidates.extend(item_candidates)
    # The Version's advisory metadata describes its first item.
    item, language = items[0], languages[0]

    # Merge only adjacent bodies with the same language/direction. Never mix title
    # semantics or languages just to fit the engine's indexing limit.
    merged = len(candidates) > MAX_TEXT_PARTS
    if merged:
        runs = []
        for candidate in candidates:
            if (runs and candidate[1] == runs[-1][0][1] == 'body'
                    and candidate[3].get('language') == runs[-1][0][3].get('language')
                    and candidate[3].get('dir', 'ltr') == runs[-1][0][3].get('dir', 'ltr')):
                runs[-1].append(candidate)
            else:
                runs.append([candidate])
        if len(runs) > MAX_TEXT_PARTS:
            raise TerminalError('too_many_text_parts', 'More than 64 text Parts cannot be grouped without mixing languages or roles')
        candidates = []
        for index, run in enumerate(runs):
            keep = min(len(run), MAX_TEXT_PARTS - len(candidates) - (len(runs) - index - 1))
            candidates.extend(run[:keep - 1])
            key, role, _, context = run[keep - 1]
            candidates.append((key, role, '\n\n'.join(entry[2] for entry in run[keep - 1:]), context))
    if sum(len(text.encode('utf-8')) for _, _, text, _ in candidates) > invocation.configuration.get('max_text_bytes', 262144):
        raise TerminalError('text_too_large', 'Text exceeds max_text_bytes; submit a smaller item')
    context_truncated = False
    for index, (key, role, text, context) in enumerate(candidates):
        if _json_bytes(context) > MAX_CONTEXT_BYTES:
            # _bound_fields edits the context; inherited dicts are shared.
            context = dict(context)
            context_truncated = _bound_fields(context, MAX_CONTEXT_BYTES, marker=True) or context_truncated
            candidates[index] = (key, role, text, context)
    parts = [Part(key=key, role=role, content=TextContent(text=text),
                  extensions={'newsml-g2.text': _extension(context)} if context else None)
             for key, role, text, context in candidates]
    parts.append(Part(key='source', role='source',
                      content=BlobContent(blob_id=source.blob_id, media_type=source.media_type)))
    document = first_document if first_document is not None else _metadata(item, language)
    common = first_common if first_common is not None else _common_metadata(item, document)
    extensions = {'newsml-g2.document': {'schema_version': '1', 'data': document},
                  'quivr.metadata': {'schema_version': '1', 'data': common},
                  'newsml-g2.xml': {'schema_version': '1', 'data': {'root': _tree(root)}}}
    if paths := invocation.configuration.get('header_paths'):
        extensions['newsml-g2.headers'] = {'schema_version': '1', 'data': _selected_headers(root, paths)}
    warnings = []
    sizes = {namespace: _json_bytes(entry) for namespace, entry in extensions.items()}
    # The keys are fixed ASCII namespace names. Count braces, commas, quotes
    # and colons around the already measured entries.
    if 1 + sum(len(namespace) + 4 + size for namespace, size in sizes.items()) > MAX_EXTENSIONS_BYTES:
        # Omit oversize trees as a whole, keeping required schema fields and a
        # marker. Small trees and metadata remain unchanged. The raw Blob is
        # always the complete source, independent of these advisory views.
        for namespace, entry in extensions.items():
            budget = MAX_COMMON_BYTES if namespace == 'quivr.metadata' else MAX_NAMESPACE_BYTES
            if sizes[namespace] <= budget:
                continue
            if namespace == 'newsml-g2.xml':
                entry['data'] = {'root': {}, 'truncated': True}
            elif namespace == 'newsml-g2.headers':
                entry['data'] = {'paths': {}, 'truncated': True}
            else:
                _bound_fields(entry['data'], budget - 128,
                              marker=namespace != 'quivr.metadata')
        context_truncated = True
    if context_truncated:
        warnings.append(ResponseWarning(code='extensions_truncated', message='Oversize advisory metadata was omitted within the extension JSON budget; the source Blob retains the complete XML'))
    if merged:
        warnings.append(ResponseWarning(code='paragraphs_grouped', message='Adjacent body Parts were grouped within 64 text Parts'))
    if not any(role != 'metadata' for _, role, _, _ in candidates):
        warnings.append(ResponseWarning(code='no_text_parts', message='No headline, slugline, caption or supported paragraph text was found; only the source Blob is retained'))
    return NormalizerResponse(
        manifest=ManifestContent(parts=parts),
        extensions={key: ExtensionEntry(**entry) for key, entry in extensions.items()},
        language=language or None,
        warnings=warnings or None,
    )
