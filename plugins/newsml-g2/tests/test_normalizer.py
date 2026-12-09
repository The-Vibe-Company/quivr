"""NewsML mapping, safety and limits at the SDK invocation boundary."""
import html
import json
import tempfile
import time
import unittest
from pathlib import Path
from unittest.mock import patch
from xml.etree.ElementTree import fromstring

import jsonschema
import yaml
from quivr_plugin.testing import build_request, expect_response, invoke_fixture
from newsml_g2 import normalizer as normalizer_module
from newsml_g2.normalizer import plugin

ROOT = Path(__file__).resolve().parent.parent
NAR = 'http://iptc.org/std/nar/2006-10-01/'


def legacy_bound_fields(data, budget, *, marker=False):
    if normalizer_module._json_bytes(data) <= budget:
        return False
    keys = list(data)
    if marker:
        data['truncated'] = True
    for key in reversed(keys):
        if normalizer_module._json_bytes(data) <= budget:
            break
        if key != 'source_type':
            del data[key]
    return True


def legacy_editorial_notes(item):
    notes = []
    seen = set()
    for node in item.findall('contentMeta/description', {'': NAR}):
        if not normalizer_module._is_quarantined_description(node):
            continue
        text = normalizer_module._text(node)
        if not text:
            continue
        bounded_text = text[:normalizer_module.MAX_EDITORIAL_NOTE_CHARS]
        key = ' '.join(bounded_text.split())
        if key in seen:
            continue
        if normalizer_module._json_bytes(notes + [bounded_text]) > normalizer_module.MAX_EDITORIAL_NOTES_BYTES:
            break
        seen.add(key)
        notes.append(bounded_text)
        if len(notes) >= normalizer_module.MAX_EDITORIAL_NOTES:
            break
    return notes


class Normalizer(unittest.TestCase):
    def invoke(self, xml, configuration=None):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory)
            (path / 'item.xml').write_bytes(xml.encode() if isinstance(xml, str) else xml)
            (path / 'fixture.json').write_text(json.dumps({
                'input': {'path': 'item.xml', 'media_type': 'application/vnd.iptc.g2.newsitem+xml'},
                'configuration': configuration or {},
            }))
            return invoke_fixture(plugin, path / 'fixture.json')

    def test_multilingual_golden_mapping_and_source(self):
        fixture = ROOT / 'fixtures' / 'sample.json'
        response = expect_response(invoke_fixture(plugin, fixture))
        actual = response.to_dict()
        source = actual['manifest']['parts'].pop()
        self.assertEqual(source['content']['blob_id'], build_request(fixture).input.blob_id)
        self.assertEqual(source['role'], 'source')
        self.assertEqual(actual, json.loads((ROOT / 'tests' / 'data' / 'sample.expected.json').read_text()))

    def test_optional_metadata_and_namespace_collisions(self):
        xml = f'<newsItem xmlns="{NAR}" xmlns:x="urn:example:wire" guid="urn:example:minimal" version="1"><contentMeta><x:headline>False title</x:headline></contentMeta><contentSet><inlineXML xml:lang="he"><x:p>False body</x:p><p xmlns="">שלום</p><h:p xmlns:h="http://www.w3.org/1999/xhtml">Hello</h:p></inlineXML></contentSet></newsItem>'
        response = expect_response(self.invoke(xml))
        self.assertEqual(response.language, 'he')
        self.assertEqual([p.role for p in response.manifest.parts], ['body', 'body', 'source'])
        self.assertEqual([p.content.text for p in response.manifest.parts[:-1]], ['שלום', 'Hello'])
        document = response.extensions['newsml-g2.document'].data
        self.assertEqual(document, {'guid': 'urn:example:minimal', 'version': '1', 'language': 'he'})
        self.assertEqual(response.extensions['quivr.metadata'].data,
                         {'source_type': 'news_item', 'language': 'he'})
        tree = response.extensions['newsml-g2.xml'].data['root']
        self.assertEqual(tree['children'][0]['children'][0]['name'], '{urn:example:wire}headline')
        inline = tree['children'][1]['children'][0]
        self.assertEqual((inline['children'][0]['name'], inline['children'][0]['text']),
                         ('{urn:example:wire}p', 'False body'))

    def test_common_metadata_dates_and_geographic_subjects(self):
        # Owns advisory date handling: malformed firstCreated must not hide a
        # usable revision date or fail an otherwise valid news item.
        for first, version, expected in [
            ('2026-01-02T12:00:00+02:00', '2026-01-03T00:00:00Z', '2026-01-02T10:00:00Z'),
            ('2026-02-30T12:00:00Z', '2026-01-03T00:00:00.123456789Z', '2026-01-03T00:00:00.123456789Z'),
            ('2026-01-02', '2026-01-03T00:00:00', None),
            ('2026-01-02T12:00:00+02:00:01', '2026-01-03T00:00:60Z', None),
        ]:
            with self.subTest(first=first, version=version):
                xml = f'<newsItem xmlns="{NAR}"><itemMeta><firstCreated>{first}</firstCreated><versionCreated>{version}</versionCreated></itemMeta><contentMeta><language tag="fr"/><subject type="cpnat:geoArea" qcode="iso3166-1a2:FR"><name>France</name></subject><subject type="cpnat:geoArea" uri="urn:example:port"><name>Port</name><broader qcode="iso3166-1a2:FR"/></subject></contentMeta></newsItem>'
                response = expect_response(self.invoke(xml))
                self.assertEqual([part.role for part in response.manifest.parts], ['source'])
                self.assertEqual([warning.code for warning in response.warnings or []], ['no_text_parts'])
                common = response.extensions['quivr.metadata']
                self.assertEqual(common.schema_version, '1')
                self.assertEqual(common.data, {
                    'source_type': 'news_item', 'language': 'fr',
                    'subjects': ['iso3166-1a2:FR', 'urn:example:port'],
                    'country': ['FR'], 'place': ['France', 'Port'],
                    **({'published_at': expected} if expected else {}),
                })
                self.assertEqual(response.extensions['newsml-g2.document'].data['first_created'], first)

    def test_common_metadata_bounds_keep_small_source_values(self):
        # The shared schema cannot accept the unbounded source strings/arrays;
        # the invocation boundary owns bounding with marked source metadata loss.
        name = 'é' * 201
        keywords = ''.join(f'<keyword>{i:02d}-{name}</keyword>' for i in range(51))
        xml = f'<newsItem xmlns="{NAR}"><itemMeta><provider uri=" " qcode="{name}"/></itemMeta><contentMeta><creator><name>{name}</name></creator><creator><name>{name}extra</name></creator><creator uri=" " qcode="author:1"/><creator>Writer<name/></creator><keyword> </keyword>{keywords}<subject uri=" " qcode=" "><name/><name>Topic</name></subject><subject/><located qcode="place:1"><name> </name></located><located/></contentMeta></newsItem>'
        response = expect_response(self.invoke(xml))
        self.assertEqual(response.extensions['quivr.metadata'].data, {
            'source_type': 'news_item', 'source': 'é' * 200,
            'author': ['é' * 200, 'author:1', 'Writer'],
            'subjects': ['Topic'], 'place': ['place:1'],
            'tags': [f'{i:02d}-' + 'é' * 197 for i in range(50)],
        })
        self.assertEqual(response.extensions['newsml-g2.document'].data['provider'][0]['qcode'], name)
        self.assertTrue(response.extensions['newsml-g2.document'].data['truncated'])
        self.assertNotIn('keywords', response.extensions['newsml-g2.document'].data)

    def test_single_item_message_keeps_wrapper_and_selected_headers(self):
        xml = f'<newsMessage xmlns="{NAR}" xmlns:x="urn:example:wire"><header><x:delivery id="a">first</x:delivery><x:delivery id="b">second</x:delivery></header><itemSet><newsItem guid="urn:example:1" version="2" xml:lang="ar"><contentMeta><headline>خبر</headline></contentMeta></newsItem></itemSet></newsMessage>'
        response = expect_response(self.invoke(xml, {'header_paths': ['header/{urn:example:wire}delivery']}))
        self.assertEqual(response.extensions['newsml-g2.document'].data['guid'], 'urn:example:1')
        headers = response.extensions['newsml-g2.headers'].data['paths']
        self.assertEqual([v['text'] for v in headers['header/{urn:example:wire}delivery']], ['first', 'second'])
        self.assertEqual(response.extensions['newsml-g2.xml'].data['root']['name'], f'{{{NAR}}}newsMessage')

    def test_nitf_message_uses_inherited_language_and_mixed_text(self):
        response = expect_response(invoke_fixture(plugin, ROOT / 'fixtures' / 'message.json'))
        self.assertEqual(response.language, 'en')
        self.assertEqual([p.content.text for p in response.manifest.parts if p.content.kind == 'text'],
                         ['Ferry timetable updated', 'The ferry departs at noon.'])
        self.assertEqual(response.extensions['newsml-g2.document'].data['signals'], [{'qcode': 'sig:update'}])

    def test_invalid_and_unsafe_xml_is_terminal(self):
        cases = [
            ('<broken>', 'invalid_xml'),
            ('<!DOCTYPE newsItem [<!ENTITY e SYSTEM "file:///etc/passwd">]><newsItem>&e;</newsItem>', 'unsafe_xml'),
            ('<!DOCTYPE newsItem><newsItem/>', 'unsafe_xml'),
            ('<?xml version="1.0" encoding="UTF-16"?><!DOCTYPE newsItem><newsItem/>'.encode('utf-16'), 'unsafe_xml'),
            ('<newsItem/>', 'unsupported_document'),
            (f'<newsMessage xmlns="{NAR}"><itemSet/></newsMessage>', 'item_count'),
            (f'<newsMessage xmlns="{NAR}"><itemSet><newsItem/><packageItem/></itemSet></newsMessage>', 'item_count'),
        ]
        for xml, code in cases:
            with self.subTest(code=code, xml=xml):
                reply = self.invoke(xml)
                self.assertEqual((reply.status, reply.body['code'], reply.body['retryable']), (422, code, False))

    def test_invalid_response_language_is_rejected_at_the_sdk_boundary(self):
        reply = self.invoke(f'<newsItem xmlns="{NAR}" xml:lang="invalid_language"/>')
        self.assertEqual((reply.status, reply.body['code'], reply.body['retryable']),
                         (500, 'invalid_response', False))
        self.assertIn('/language:', reply.body['message'])

    def test_input_tree_and_output_limits_fail_without_silent_loss(self):
        for xml, config, code in [
            (f'<newsItem xmlns="{NAR}">' + 'x' * 1024 + '</newsItem>', {'max_input_bytes': 1024}, 'input_too_large'),
            (f'<newsItem xmlns="{NAR}">' + '<x>' * 65 + '</x>' * 65 + '</newsItem>', {}, 'xml_too_complex'),
            (f'<newsItem xmlns="{NAR}">' + '<x/>' * 10000 + '</newsItem>', {}, 'xml_too_complex'),
            (f'<newsItem xmlns="{NAR}"><contentSet><inlineXML><p xmlns="">' + 'ع' * 600 + '</p></inlineXML></contentSet></newsItem>', {'max_text_bytes': 1024}, 'text_too_large'),
        ]:
            with self.subTest(code=code):
                reply = self.invoke(xml, config)
                self.assertEqual((reply.status, reply.body['code']), (422, code))

    def test_limits_accept_exact_boundaries(self):
        prefix = f'<newsItem xmlns="{NAR}">'
        suffix = '</newsItem>'
        xml = prefix + 'x' * (1024 - len(prefix.encode()) - len(suffix)) + suffix
        self.assertEqual(self.invoke(xml, {'max_input_bytes': 1024}).status, 200)
        xml = prefix + '<x>' * 63 + '</x>' * 63 + suffix
        self.assertEqual(self.invoke(xml).status, 200)
        xml = prefix + '<x/>' * 9999 + suffix
        self.assertEqual(self.invoke(xml).status, 200)
        xml = prefix + '<contentSet><inlineXML><p xmlns="">' + 'ع' * 512 + '</p></inlineXML></contentSet>' + suffix
        self.assertEqual(self.invoke(xml, {'max_text_bytes': 1024}).status, 200)

    def test_alternating_languages_cannot_be_silently_combined(self):
        xml = f'<newsItem xmlns="{NAR}"><contentSet><inlineXML>' + ''.join(
            f'<p xmlns="" xml:lang="{("en", "ar")[n % 2]}">Text {n}</p>' for n in range(65)
        ) + '</inlineXML></contentSet></newsItem>'
        reply = self.invoke(xml)
        self.assertEqual((reply.status, reply.body['code']), (422, 'too_many_text_parts'))

    def test_paragraph_grouping_preserves_order_language_and_boundaries(self):
        xml = f'<newsItem xmlns="{NAR}" xml:lang="en"><contentMeta><headline>Title</headline></contentMeta><contentSet><inlineXML><p xmlns="">A <b>bold</b> tail</p>' + ''.join(f'<p xmlns="">{n}</p>' for n in range(70)) + '<p xmlns="" xml:lang="ar" dir="rtl">خبر</p></inlineXML></contentSet></newsItem>'
        response = expect_response(self.invoke(xml))
        text_parts = [p for p in response.manifest.parts if p.content.kind == 'text']
        self.assertLessEqual(len(text_parts), 64)
        self.assertEqual('\n\n'.join(p.content.text for p in text_parts[1:]), 'A bold tail\n\n' + '\n\n'.join(map(str, range(70))) + '\n\nخبر')
        self.assertEqual(text_parts[-1].extensions['newsml-g2.text'].data, {'language': 'ar', 'dir': 'rtl'})

        # Omitted direction means ltr in NewsML-G2, so spelling it explicitly
        # on alternating paragraphs must not create incompatible text groups.
        xml = f'<newsItem xmlns="{NAR}" xml:lang="en"><contentSet><inlineXML>' + ''.join(
            f'<p xmlns=""{("", " dir=\"ltr\"")[n % 2]}>{n}</p>' for n in range(65)
        ) + '</inlineXML></contentSet></newsItem>'
        response = expect_response(self.invoke(xml))
        bodies = [p for p in response.manifest.parts if p.role == 'body']
        self.assertEqual(len(bodies), 64)
        self.assertEqual('\n\n'.join(p.content.text for p in bodies), '\n\n'.join(map(str, range(65))))

    def test_header_paths_are_literal_and_configuration_is_validated(self):
        xml = f'<newsItem xmlns="{NAR}"/>'
        for path in ['../itemMeta', 'header/*', 'header/x[1]', 'header//x']:
            with self.subTest(path=path):
                reply = self.invoke(xml, {'header_paths': [path]})
                self.assertEqual(reply.body['code'], 'invalid_configuration')

    def _validate_document_and_common_schemas(self, response):
        manifest = yaml.safe_load((ROOT / 'quivr-plugin.yaml').read_text(encoding='utf-8'))
        doc_schema = manifest['extensions']['newsml-g2.document']['1']
        jsonschema.validate(response.extensions['newsml-g2.document'].data, doc_schema)
        common_schema = json.loads((ROOT.parent.parent / 'contracts' / 'shared' / 'v0' / 'common-metadata.schema.json').read_text(encoding='utf-8'))
        jsonschema.validate(response.extensions['quivr.metadata'].data, common_schema)

    def test_depicted_persons_come_from_picture_person_subjects_only(self):
        long_name = 'é' * 300
        subjects = (
            '<subject type="cpnat:person" qcode="person:1"><name>Jane Example</name><name xml:lang="fr">Jane Exemple</name></subject>'
            '<subject type="http://cv.iptc.org/newscodes/cpnature/person" uri="urn:example:person:2"><name>John Sample</name></subject>'
            '<subject type="cpnat:person" qcode="person:1"><name>Jane Example</name></subject>'
            '<subject type="cpnat:person" qcode="person:nameless"/>'
            '<subject type="cpnat:organisation"><name>Example Harbour Authority</name></subject>'
            f'<subject type="cpnat:person"><name>{long_name}</name></subject>'
            + ''.join(f'<subject type="cpnat:person"><name>Person {i}</name></subject>' for i in range(40))
        )
        caption = '<description role="drol:caption">Barack Obama greets John Kerry at the harbour.</description>'
        picture = expect_response(self.invoke(
            f'<newsItem xmlns="{NAR}"><itemMeta><itemClass qcode="ninat:picture"/></itemMeta>'
            f'<contentMeta>{caption}{subjects}</contentMeta></newsItem>'))
        persons = picture.extensions['quivr.metadata'].data['persons']
        self.assertEqual(persons[:3], ['Jane Example', 'John Sample', 'é' * 256])
        self.assertEqual(len(persons), 32)
        self.assertNotIn('Example Harbour Authority', persons)
        jsonschema.validate(picture.extensions['quivr.metadata'].data, json.loads(
            (ROOT.parent.parent / 'contracts' / 'shared' / 'v0' / 'common-metadata.schema.json').read_text()))
        text = expect_response(self.invoke(
            f'<newsItem xmlns="{NAR}"><itemMeta><itemClass qcode="ninat:text"/></itemMeta>'
            f'<contentMeta><headline>Talks</headline>{subjects}</contentMeta></newsItem>'))
        self.assertNotIn('persons', text.extensions['quivr.metadata'].data)
        captioned = expect_response(self.invoke(
            f'<newsItem xmlns="{NAR}"><itemMeta><itemClass qcode="ninat:picture"/></itemMeta>'
            f'<contentMeta>{caption}</contentMeta></newsItem>'))
        self.assertNotIn('persons', captioned.extensions['quivr.metadata'].data)

    def test_photo_item_extracts_caption_source_type_and_remote_content(self):
        response = expect_response(invoke_fixture(plugin, ROOT / 'fixtures' / 'photo.json'))
        self.assertIsNone(response.warnings)
        self.assertEqual(response.language, 'en')
        self.assertEqual(
            [(p.key, p.role, p.content.text if p.content.kind == 'text' else None) for p in response.manifest.parts],
            [
                ('headline-1', 'title', 'Harbour lighthouse at sunrise'),
                ('slugline-1', 'body', 'HARBOUR-LIGHTHOUSE'),
                ('caption-1', 'caption', 'Fishing boats pass the eastern breakwater beneath the harbour lighthouse at dawn.'),
                ('context-1', 'caption', 'The eastern breakwater was restored earlier this winter.'),
                (
                    'metadata-1',
                    'metadata',
                    'Location: East Pier, France\n'
                    'Country: FR\n'
                    'Captured: 2026-02-14T06:30:00Z\n'
                    'Topics: weather, Jane Example, John Sample\n'
                    'Keywords: lighthouse, harbour\n'
                    'Creator: Example Photographer\n'
                    'Slug: HARBOUR LIGHTHOUSE\n'
                    'Orientation: horizontal',
                ),
                ('source', 'source', None),
            ],
        )
        self.assertEqual(response.manifest.parts[2].extensions['newsml-g2.text'].data, {'language': 'en'})
        self.assertEqual(response.manifest.parts[3].extensions['newsml-g2.text'].data, {'language': 'en'})
        self.assertEqual(response.manifest.parts[4].extensions['newsml-g2.text'].data, {'language': 'en'})
        self.assertEqual(response.extensions['quivr.metadata'].data, {
            'source_type': 'photo',
            'language': 'en',
            'published_at': '2026-02-14T06:30:00Z',
            'source': 'https://example.com/photos',
            'author': ['urn:example:photographer:1'],
            'subjects': ['weather', 'Jane Example', 'John Sample'],
            'tags': ['lighthouse', 'harbour'],
            'place': ['East Pier', 'France'],
            'country': ['FR'],
            'persons': ['Jane Example', 'John Sample'],
        })
        document = response.extensions['newsml-g2.document'].data
        self.assertEqual(document['content_created'], '2026-02-14T06:30:00Z')
        self.assertEqual(document['first_created'], '2026-02-14T08:00:00Z')
        self.assertEqual(document['version_created'], '2026-02-14T08:15:00Z')
        self.assertEqual(document['subheadline'], 'Dawn departures along the breakwater')
        self.assertEqual(document['by'], 'Example Photographer')
        self.assertEqual(document['creditline'], 'Example Photo Desk')
        self.assertEqual(document['info_source'], [{'qcode': 'source:harbour-desk', 'names': ['Harbour Desk']}])
        self.assertEqual(document['editorial_notes'], ['ROUTING: Desk verification complete.'])
        self.assertEqual(document['remote_content'], [
            {
                'href': 'https://example.com/media/lighthouse-preview.jpg',
                'rendition': 'rnd:preview',
                'contenttype': 'image/jpeg',
                'width': 640,
                'height': 426,
                'size': 48210,
                'residref': 'urn:example:media:lighthouse:preview',
            },
            {
                'href': 'https://example.com/media/lighthouse-highres.jpg',
                'rendition': 'rnd:highRes',
                'contenttype': 'image/jpeg',
                'width': 2400,
                'height': 1600,
                'size': 894120,
                'residref': 'urn:example:media:lighthouse:highres',
            },
        ])
        self._validate_document_and_common_schemas(response)

    def test_caption_role_preference_deduplication_and_text_article_guard(self):
        # Caption roles take priority over summaries/unroled descriptions, duplicate
        # texts collapse, and a caption-only photo infers language without no_text_parts.
        xml = (
            f'<newsItem xmlns="{NAR}">'
            '<itemMeta><itemClass uri="http://cv.iptc.org/newscodes/ninature/picture"/></itemMeta>'
            '<contentMeta>'
            '<description role="drol:summary">Short summary omitted when caption exists.</description>'
            '<description>Unroled note omitted when caption exists.</description>'
            '<description role="drol:caption" xml:lang="fr">  Bateaux amarrés au quai nord.  </description>'
            '<description role="descRole:caption" xml:lang="fr">Bateaux   amarrés au quai nord.</description>'
            '<description role="caption" xml:lang="en">Boats moored along the northern quay.</description>'
            '</contentMeta></newsItem>'
        )
        response = expect_response(self.invoke(xml))
        self.assertIsNone(response.warnings)
        self.assertEqual(response.language, 'fr')
        self.assertEqual(response.extensions['quivr.metadata'].data['source_type'], 'photo')
        self.assertEqual(
            [(p.key, p.role, p.content.text, p.extensions['newsml-g2.text'].data)
             for p in response.manifest.parts if p.content.kind == 'text'],
            [
                ('caption-1', 'caption', 'Bateaux amarrés au quai nord.', {'language': 'fr'}),
                ('caption-2', 'caption', 'Boats moored along the northern quay.', {'language': 'en'}),
            ],
        )

        # Fallback tiers: roleuri and QCode-list role are recognized as caption roles;
        # unroled description wins next, otherwise Tier 3 summary/abstract/short only.
        for desc_xml, expected_text in [
            ('<description>Unroled note.</description><description roleuri="http://cv.iptc.org/newscodes/descriptionrole/caption">URI caption.</description>', 'URI caption.'),
            ('<description>Unroled note.</description><description role="drol:main drol:caption">List role caption.</description>', 'List role caption.'),
            ('<description role="drol:abstract">Ignored abstract</description><description>Generic photo caption.</description>', 'Generic photo caption.'),
            ('<description role="drol:abstract">Fallback abstract caption.</description>', 'Fallback abstract caption.'),
        ]:
            with self.subTest(expected=expected_text):
                reply = expect_response(self.invoke(f'<newsItem xmlns="{NAR}"><contentMeta>{desc_xml}</contentMeta></newsItem>'))
                self.assertIsNone(reply.warnings)
                self.assertEqual([(p.key, p.role, p.content.text) for p in reply.manifest.parts if p.content.kind == 'text'],
                                 [('caption-1', 'body', expected_text)])

        # Picture with both description and inlineXML keeps XML source order (caption
        # before paragraph) and skips captions repeating headline or paragraph text.
        mixed_photo_xml = (
            f'<newsItem xmlns="{NAR}" xml:lang="en">'
            '<itemMeta><itemClass qcode="ninat:picture"/></itemMeta>'
            '<contentMeta>'
            '<headline>Harbour beacon</headline>'
            '<description role="drol:caption">Harbour beacon</description>'
            '<description role="drol:caption">Beacon glowing at dusk.</description>'
            '<description role="drol:caption">Extended photo note.</description>'
            '</contentMeta>'
            '<contentSet><inlineXML><p xmlns="">Extended photo note.</p><p xmlns="">Second paragraph.</p></inlineXML></contentSet>'
            '</newsItem>'
        )
        mixed_photo = expect_response(self.invoke(mixed_photo_xml))
        self.assertEqual(
            [(p.key, p.role, p.content.text) for p in mixed_photo.manifest.parts if p.content.kind == 'text'],
            [
                ('headline-1', 'title', 'Harbour beacon'),
                ('caption-1', 'caption', 'Beacon glowing at dusk.'),
                ('paragraph-1', 'body', 'Extended photo note.'),
                ('paragraph-2', 'body', 'Second paragraph.'),
            ],
        )

        # Non-picture text articles with inlineXML paragraphs keep source_type news_item
        # and do not emit contentMeta/description as duplicate body Parts.
        article_xml = (
            f'<newsItem xmlns="{NAR}" xml:lang="en">'
            '<itemMeta><itemClass qcode="ninat:text"/></itemMeta>'
            '<contentMeta><headline>Ferry schedule</headline><description role="drol:summary">Brief summary</description></contentMeta>'
            '<contentSet><inlineXML><p xmlns="">The morning ferry departs at eight.</p></inlineXML></contentSet>'
            '</newsItem>'
        )
        article = expect_response(self.invoke(article_xml))
        self.assertEqual(article.extensions['quivr.metadata'].data['source_type'], 'news_item')
        self.assertEqual([p.key for p in article.manifest.parts], ['headline-1', 'paragraph-1', 'source'])

        # Multi-item message prefixes photo caption keys by item position.
        msg_xml = (
            f'<newsMessage xmlns="{NAR}" xml:lang="en"><itemSet>'
            '<newsItem guid="urn:example:text:1"><contentMeta><headline>Report</headline></contentMeta><contentSet><inlineXML><p xmlns="">Body text.</p></inlineXML></contentSet></newsItem>'
            '<newsItem guid="urn:example:photo:2"><itemMeta><itemClass qcode="ninat:picture"/></itemMeta><contentMeta><description role="drol:caption">Second item photo caption.</description></contentMeta></newsItem>'
            '</itemSet></newsMessage>'
        )
        msg = expect_response(self.invoke(msg_xml))
        self.assertEqual(
            [(p.key, p.role, p.content.text) for p in msg.manifest.parts if p.content.kind == 'text'],
            [('item-1-headline-1', 'title', 'Report'), ('item-1-paragraph-1', 'body', 'Body text.'), ('item-2-caption-1', 'caption', 'Second item photo caption.')],
        )

    def test_local_name_caption_context_and_quarantine_editorial_notes(self):
        xml = (
            f'<newsItem xmlns="{NAR}" xml:lang="en">'
            '<itemMeta><itemClass qcode="ninat:picture"/></itemMeta>'
            '<contentMeta>'
            '<description role="extrole:comment">WIRE COMMENT: verify embargo before syndication.</description>'
            '<description role="extrole:edNote">EDNOTE: replaces earlier transmission.</description>'
            '<description role="extrole:routingCode">ROUTING: desk-eu</description>'
            '<description role="extrole:usageTerms">USAGE: editorial use only</description>'
            '<description role="extrole:captionCredit">CREDIT: Archive Desk</description>'
            '<description role="extrole:captionContentDescription">Cyclists cross the mountain pass during the morning stage.</description>'
            '<description role="extrole:captionContext">The pass was closed for roadworks the previous week.</description>'
            '<description role="extrole:contextDescription">Cyclists cross the mountain pass during the morning stage.</description>'
            '<description role="drol:summary">Summary omitted when Tier 1 caption exists.</description>'
            '</contentMeta></newsItem>'
        )
        response = expect_response(self.invoke(xml))
        self.assertIsNone(response.warnings)
        self.assertEqual(
            [(p.key, p.role, p.content.text) for p in response.manifest.parts if p.content.kind == 'text'],
            [
                ('caption-1', 'caption', 'Cyclists cross the mountain pass during the morning stage.'),
                ('context-1', 'caption', 'The pass was closed for roadworks the previous week.'),
            ],
        )
        self.assertEqual(
            response.extensions['newsml-g2.document'].data['editorial_notes'],
            [
                'WIRE COMMENT: verify embargo before syndication.',
                'EDNOTE: replaces earlier transmission.',
                'ROUTING: desk-eu',
                'USAGE: editorial use only',
                'CREDIT: Archive Desk',
            ],
        )
        self._validate_document_and_common_schemas(response)

        # Non-picture items emit context Parts with role "body" and never fall back to unknown roles.
        non_pic_xml = (
            f'<newsItem xmlns="{NAR}" xml:lang="en">'
            '<contentMeta>'
            '<description role="extrole:captionContext">Background context for dispatch.</description>'
            '<description role="extrole:unknownWireTag">Opaque tag must not leak.</description>'
            '</contentMeta></newsItem>'
        )
        non_pic = expect_response(self.invoke(non_pic_xml))
        self.assertEqual(
            [(p.key, p.role, p.content.text) for p in non_pic.manifest.parts if p.content.kind == 'text'],
            [('context-1', 'body', 'Background context for dispatch.')],
        )

    def test_comment_only_description_never_leaks_into_caption_or_body(self):
        for item_class in ('<itemMeta><itemClass qcode="ninat:picture"/></itemMeta>', ''):
            with self.subTest(picture=bool(item_class)):
                xml = (
                    f'<newsItem xmlns="{NAR}" xml:lang="en">'
                    f'{item_class}'
                    '<contentMeta>'
                    '<description role="extrole:comment">INTERNAL: hold for desk review.</description>'
                    '<description role="extrole:transmissionNote">TX: wire-04</description>'
                    '<description role="extrole:advisory">ADVISORY: no archive rights.</description>'
                    '<description role="extrole:restriction">RESTRICTION: region-limited.</description>'
                    '<description role="extrole:instruction">INSTRUCTION: crop left margin.</description>'
                    '<description role="extrole:unrecognizedRole">Must not fall back to body.</description>'
                    '</contentMeta></newsItem>'
                )
                response = expect_response(self.invoke(xml))
                self.assertEqual([p.role for p in response.manifest.parts], ['source'])
                self.assertEqual([w.code for w in response.warnings or []], ['no_text_parts'])
                self.assertEqual(
                    response.extensions['newsml-g2.document'].data['editorial_notes'],
                    [
                        'INTERNAL: hold for desk review.',
                        'TX: wire-04',
                        'ADVISORY: no archive rights.',
                        'RESTRICTION: region-limited.',
                        'INSTRUCTION: crop left margin.',
                    ],
                )
                self._validate_document_and_common_schemas(response)

    def test_nested_skos_broader_iso3166_1a3_capture_date_orientation_and_iptc_topics(self):
        xml = (
            f'<newsItem xmlns="{NAR}" xml:lang="en">'
            '<itemMeta>'
            '<itemClass qcode="ninat:picture"/>'
            '<firstCreated>2026-04-10T18:00:00Z</firstCreated>'
            '<versionCreated>2026-04-10T19:00:00Z</versionCreated>'
            '</itemMeta>'
            '<contentMeta>'
            '<contentCreated>2026-04-09T14:25:00-05:00</contentCreated>'
            '<headline>City hall press briefing</headline>'
            '<slugline>CITY-HALL--BRIEFING-2026</slugline>'
            '<description role="extrole:contentDescription">Officials speak outside city hall.</description>'
            '<by>Alex Rivera</by>'
            '<creditline>Regional Photo Pool</creditline>'
            '<subject qcode="medtop:15000000"/>'
            '<subject qcode="subj:11006000"/>'
            '<subject qcode="medtop:20000902"><name>Public transit</name></subject>'
            '<located type="cpnat:geoArea" qcode="city:austin">'
            '<name>Austin</name>'
            '<related rel="skos:broader" type="cpnat:geoArea" qcode="state:TX">'
            '<name>Texas</name>'
            '<related rel="skos:broader" type="cpnat:geoArea" qcode="iso3166-1a3:USA">'
            '<name>United States</name>'
            '</related>'
            '</related>'
            '</located>'
            '<keyword>briefing</keyword>'
            '</contentMeta>'
            '<contentSet>'
            '<remoteContent href="https://example.com/thumb.jpg" width="200" height="200"/>'
            '<remoteContent href="https://example.com/highres.jpg" width="1600" height="2400"/>'
            '</contentSet>'
            '</newsItem>'
        )
        response = expect_response(self.invoke(xml))
        self.assertIsNone(response.warnings)
        common = response.extensions['quivr.metadata'].data
        self.assertEqual(common, {
            'source_type': 'photo',
            'language': 'en',
            'published_at': '2026-04-09T19:25:00Z',
            'author': ['Alex Rivera'],
            'subjects': ['sport', 'politics', 'Public transit'],
            'tags': ['briefing'],
            'place': ['Austin', 'Texas', 'United States'],
            'country': ['USA'],
        })
        meta_part = next(p for p in response.manifest.parts if p.key == 'metadata-1')
        self.assertEqual(meta_part.role, 'metadata')
        self.assertEqual(
            meta_part.content.text,
            'Location: Austin, Texas, United States\n'
            'Country: USA\n'
            'Captured: 2026-04-09T14:25:00-05:00\n'
            'Topics: sport, politics, Public transit\n'
            'Keywords: briefing\n'
            'Creator: Alex Rivera\n'
            'Slug: CITY HALL BRIEFING 2026\n'
            'Orientation: vertical',
        )
        self._validate_document_and_common_schemas(response)

        # Verify square orientation, date-only contentCreated fallback for published_at,
        # blank creator -> by fallback, inherited RTL dir on metadata-1, and no_text_parts warning.
        square_xml = (
            f'<newsItem xmlns="{NAR}" xml:lang="ar" dir="rtl">'
            '<itemMeta><itemClass qcode="ninat:picture"/><firstCreated>2026-04-10T18:00:00Z</firstCreated></itemMeta>'
            '<contentMeta><contentCreated>2026-04-09</contentCreated><creator><name>   </name></creator><by>Fallback Photographer</by></contentMeta>'
            '<contentSet><remoteContent href="https://example.com/sq.jpg" width="1200" height="1200"/></contentSet>'
            '</newsItem>'
        )
        sq = expect_response(self.invoke(square_xml))
        self.assertEqual(sq.extensions['quivr.metadata'].data['published_at'], '2026-04-10T18:00:00Z')
        self.assertEqual(sq.extensions['quivr.metadata'].data['author'], ['Fallback Photographer'])
        self.assertEqual(sq.extensions['newsml-g2.document'].data['content_created'], '2026-04-09')
        self.assertEqual([w.code for w in sq.warnings or []], ['no_text_parts'])
        sq_meta = next(p for p in sq.manifest.parts if p.key == 'metadata-1')
        self.assertEqual(sq_meta.extensions['newsml-g2.text'].data, {'language': 'ar', 'dir': 'rtl'})
        self.assertIn('Captured: 2026-04-09', sq_meta.content.text)
        self.assertIn('Orientation: square', sq_meta.content.text)
        self._validate_document_and_common_schemas(sq)

    def test_ninat_text_fixtures_preserve_news_item_contract(self):
        expected = {
            'sample.json': (
                'ar', [],
                [
                    ('headline-1', 'title', 'افتتاح الميناء', {'newsml-g2.text': {'language': 'ar', 'dir': 'rtl'}}),
                    ('slugline-1', 'body', 'الميناء-نقل', {'newsml-g2.text': {'language': 'ar', 'dir': 'rtl'}}),
                    ('headline-2', 'body', 'Ouverture du port', {'newsml-g2.text': {'language': 'fr', 'dir': 'ltr'}}),
                    ('paragraph-1', 'body', 'أعيد فتح الميناء اليوم.', {'newsml-g2.text': {'language': 'ar', 'dir': 'rtl'}}),
                    ('paragraph-2', 'body', 'The ferry resumes tomorrow.', {'newsml-g2.text': {'language': 'en', 'dir': 'ltr'}}),
                    ('source', 'source', 'application/vnd.iptc.g2.newsitem+xml', {}),
                ],
                {
                    'source_type': 'news_item', 'language': 'ar', 'published_at': '2026-01-02T12:00:00Z',
                    'source': 'https://example.com/news', 'author': ['urn:example:author:1'],
                    'subjects': ['medtop:20000902'], 'tags': ['ferry'], 'place': ['الميناء'], 'country': ['MA'],
                },
            ),
            'message.json': (
                'en', [],
                [
                    ('headline-1', 'title', 'Ferry timetable updated', {'newsml-g2.text': {'language': 'en'}}),
                    ('paragraph-1', 'body', 'The ferry departs at noon.', {'newsml-g2.text': {'language': 'en'}}),
                    ('source', 'source', 'application/vnd.iptc.g2.newsmessage+xml', {}),
                ],
                {'source_type': 'news_item', 'language': 'en'},
            ),
            'multi-item.json': (
                'en', [],
                [
                    ('item-1-slugline-1', 'body', 'Morning transport', {'newsml-g2.text': {'language': 'en'}}),
                    ('item-1-headline-1', 'title', 'Harbour reopened', {'newsml-g2.text': {'language': 'en'}}),
                    ('item-1-headline-2', 'body', 'Ferry service restored', {'newsml-g2.text': {'language': 'en'}}),
                    ('item-1-paragraph-1', 'body', 'The morning ferry leaves at nine.', {'newsml-g2.text': {'language': 'en'}}),
                    ('item-2-headline-1', 'body', 'Le port accueille les voyageurs', {'newsml-g2.text': {'language': 'fr'}}),
                    ('item-2-slugline-1', 'body', 'Transport maritime', {'newsml-g2.text': {'language': 'fr'}}),
                    ('item-2-paragraph-1', 'body', 'Le prochain départ est prévu à midi.', {'newsml-g2.text': {'language': 'fr'}}),
                    ('source', 'source', 'application/vnd.iptc.g2.newsmessage+xml', {}),
                ],
                {'source_type': 'news_item', 'language': 'en'},
            ),
            'oversized-header.json': (
                'en', ['extensions_truncated'],
                [
                    ('headline-1', 'title', 'Harbour weather update', {'newsml-g2.text': {'language': 'en'}}),
                    ('paragraph-1', 'body', 'A calm afternoon is forecast for the harbour.', {'newsml-g2.text': {'language': 'en', 'truncated': True}}),
                    ('source', 'source', 'application/vnd.iptc.g2.newsmessage+xml', {}),
                ],
                {'source_type': 'news_item', 'language': 'en'},
            ),
        }
        for fixture_name, (exp_lang, exp_warnings, exp_parts, exp_common) in expected.items():
            with self.subTest(fixture=fixture_name):
                response = expect_response(invoke_fixture(plugin, ROOT / 'fixtures' / fixture_name))
                actual_parts = [
                    (
                        part.key,
                        part.role,
                        part.content.text if part.content.kind == 'text' else part.content.media_type,
                        {k: v.data for k, v in (part.extensions or {}).items()},
                    )
                    for part in response.manifest.parts
                ]
                self.assertEqual(response.language, exp_lang)
                self.assertEqual([w.code for w in response.warnings or []], exp_warnings)
                self.assertEqual(actual_parts, exp_parts)
                self.assertEqual(response.extensions['quivr.metadata'].data, exp_common)
                self._validate_document_and_common_schemas(response)

    def test_remote_content_metadata_sanitization_and_bounding(self):
        renditions = [
            '<remoteContent/>',
            f'<remoteContent unknown="secret" href="javascript:alert(1)" rendition="rnd:thumb" contenttype="image/jpeg" width="-10" height="abc" size="99999999999999999999" residref="{"r" * 257}"/>',
            f'<remoteContent href="https://example.com/{"a" * 2040}" rendition="rnd:inline&#10;break" residref="res:0"/>',
            '<remoteContent href="file:///etc/passwd" contenttype="image/jpeg" width="800" height="600" size="0"/>',
        ] + [
            f'<remoteContent href="photos/harbour-{i:02d}.jpg" rendition="rnd:r{i:02d}" contenttype="image/jpeg" width="{100 + i}" height="{80 + i}" size="{1000 + i}" residref="res:{i:02d}"/>'
            for i in range(1, 16)
        ]
        xml = f'<newsItem xmlns="{NAR}"><itemMeta><itemClass qcode="ninat:picture"/></itemMeta><contentMeta><description role="drol:caption">Harbour photo.</description></contentMeta><contentSet>{"".join(renditions)}</contentSet></newsItem>'
        response = expect_response(self.invoke(xml))
        remote = response.extensions['newsml-g2.document'].data['remote_content']
        self.assertEqual(len(remote), 16)
        self.assertEqual(remote[0], {'rendition': 'rnd:thumb', 'contenttype': 'image/jpeg'})
        self.assertEqual(remote[1], {'residref': 'res:0'})
        self.assertEqual(remote[2], {'contenttype': 'image/jpeg', 'width': 800, 'height': 600, 'size': 0})
        self.assertEqual(remote[3]['href'], 'photos/harbour-01.jpg')
        self.assertEqual(remote[-1]['residref'], 'res:13')
        self._validate_document_and_common_schemas(response)

        # Aggregate byte cap retains renditions that fit instead of losing all of them.
        large_href = 'https://example.com/' + 'x' * 1500
        many_large = ''.join(f'<remoteContent href="{large_href}" residref="res:{i}"/>' for i in range(10))
        large_xml = f'<newsItem xmlns="{NAR}"><itemMeta><itemClass qcode="ninat:picture"/></itemMeta><contentMeta><description role="drol:caption">Harbour photo.</description></contentMeta><contentSet>{many_large}</contentSet></newsItem>'
        large_resp = expect_response(self.invoke(large_xml))
        large_remote = large_resp.extensions['newsml-g2.document'].data['remote_content']
        self.assertEqual(len(large_remote), 2)
        self.assertEqual(large_remote[0]['residref'], 'res:0')
        self.assertEqual(large_remote[1]['residref'], 'res:1')
        self._validate_document_and_common_schemas(large_resp)

    def test_inherited_context_is_copied_only_when_language_or_direction_is_mutated(self):
        xml = (
            f'<newsMessage xmlns="{NAR}"><itemSet>'
            '<newsItem guid="urn:example:one" version="1"><contentMeta><language tag="fr"/><headline>Un</headline></contentMeta>'
            '<contentSet><inlineXML><p xmlns="">Texte</p></inlineXML></contentSet></newsItem>'
            '<newsItem guid="urn:example:two" version="1"><contentMeta><headline>Two</headline></contentMeta>'
            '<contentSet><inlineXML><p xmlns="">Body</p></inlineXML></contentSet></newsItem>'
            '</itemSet></newsMessage>'
        )
        response = expect_response(self.invoke(xml))
        self.assertEqual(response.language, 'fr')
        parts = [p for p in response.manifest.parts if p.content.kind == 'text']
        self.assertEqual([p.content.text for p in parts], ['Un', 'Texte', 'Two', 'Body'])
        self.assertEqual(parts[0].extensions['newsml-g2.text'].data, {'language': 'fr'})
        self.assertEqual(parts[1].extensions['newsml-g2.text'].data, {'language': 'fr'})
        self.assertIsNone(parts[2].extensions)
        self.assertIsNone(parts[3].extensions)

    def test_json_budget_helpers_preserve_exact_bytes(self):
        for index in range(60):
            data = {'source_type': 'news_item', 'truncated': index % 3 == 0,
                    'language': 'en', 'dir': 'rtl'}
            for number in range(index % 8):
                data[f'key-{number}'] = ('a&<b>' * (number + 1)) + 'é' * (index % 4) + ('\u2028' if number % 2 else '')
            for budget in (0, 10, 50, 120, 400):
                for marker in (False, True):
                    with self.subTest(index=index, budget=budget, marker=marker):
                        legacy = dict(data)
                        current = dict(data)
                        expected = legacy_bound_fields(legacy, budget, marker=marker)
                        actual = normalizer_module._bound_fields(current, budget, marker=marker)
                        self.assertEqual(actual, expected)
                        self.assertEqual(current, legacy)

        data = {'source_type': 'news_item'}
        data.update({f'key-{number:03d}': ('a&<b>' * 20) + str(number) for number in range(300)})
        budget = normalizer_module._json_bytes(data) // 2
        legacy_times, current_times = [], []
        for _ in range(3):
            legacy = dict(data)
            started = time.perf_counter()
            legacy_bound_fields(legacy, budget, marker=True)
            legacy_times.append(time.perf_counter() - started)
            current = dict(data)
            started = time.perf_counter()
            normalizer_module._bound_fields(current, budget, marker=True)
            current_times.append(time.perf_counter() - started)
        self.assertEqual(current, legacy)
        legacy_seconds, current_seconds = min(legacy_times), min(current_times)
        print(f'\nbound_fields 300 keys: before {legacy_seconds:.6f}s, after {current_seconds:.6f}s')
        self.assertLess(current_seconds, legacy_seconds)

    def test_editorial_note_budget_matches_legacy_bytes_at_boundaries(self):
        text = ('A&B<C>' * 70) + ('é' * 40) + '\u2028'
        descriptions = ''.join(
            f'<description role="extrole:comment">{html.escape(f"{text}{number}")}</description>'
            for number in range(30)
        )
        xml = f'<newsItem xmlns="{NAR}"><contentMeta>{descriptions}</contentMeta></newsItem>'
        item = fromstring(xml)
        notes = normalizer_module._editorial_notes(item)
        self.assertEqual(notes, legacy_editorial_notes(item))
        self.assertLessEqual(len(notes), normalizer_module.MAX_EDITORIAL_NOTES)
        if len(notes) < 30:
            next_note = f'{text}{len(notes)}'
            self.assertGreater(
                normalizer_module._json_bytes(notes + [next_note]),
                normalizer_module.MAX_EDITORIAL_NOTES_BYTES,
            )
        response = expect_response(self.invoke(xml))
        self.assertEqual(response.extensions['newsml-g2.document'].data['editorial_notes'], notes)

    def test_editorial_note_benchmark_before_after(self):
        text = 'A&B<C>' * 50
        descriptions = ''.join(
            f'<description role="extrole:comment">{html.escape(f"{text}{number}")}</description>'
            for number in range(500)
        )
        item = fromstring(f'<newsItem xmlns="{NAR}"><contentMeta>{descriptions}</contentMeta></newsItem>')
        with patch.object(normalizer_module, 'MAX_EDITORIAL_NOTES', 500), \
                patch.object(normalizer_module, 'MAX_EDITORIAL_NOTES_BYTES', 10 ** 9):
            legacy_times, current_times = [], []
            for _ in range(3):
                started = time.perf_counter()
                legacy = legacy_editorial_notes(item)
                legacy_times.append(time.perf_counter() - started)
                started = time.perf_counter()
                current = normalizer_module._editorial_notes(item)
                current_times.append(time.perf_counter() - started)
        self.assertEqual(current, legacy)
        legacy_seconds, current_seconds = min(legacy_times), min(current_times)
        print(f'\neditorial_notes 500 notes: before {legacy_seconds:.6f}s, after {current_seconds:.6f}s')
        self.assertLess(current_seconds, legacy_seconds)
