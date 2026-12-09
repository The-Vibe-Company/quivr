"""Pure-Python neural funnel, regional compile helpers, and FP8 parity harness for H100 reranking.

No Modal, torch, or transformers imports occur at module import time so every contract, property,
and parity metric can be verified in CPU-only CI while `inference_h100.py` wires these primitives
to live H100 models.
"""
import dataclasses
import hashlib
import math
import threading

import reranker_api as rr

ALLOWED_FUNNEL_MODELS = ('Qwen/Qwen3-Reranker-0.6B',)
# Validated shorthand presets for `RERANKER_FUNNEL` (still opt-in: the default stays '' = off).
# `qwen3-0.6b-m20`: 0.6B Stage-1 keeps the top M=20 for 4B Stage-2 with no head protection
# (measured on 1x H100: 1.62-1.85x rerank speedup at Recall@10=1.0000, NDCG@10=1.000000).
FUNNEL_PRESETS = {
    'qwen3-0.6b-m20': 'Qwen/Qwen3-Reranker-0.6B:20:0',
}
DEFAULT_COMPILE_MAX_RECOMPILES = 8
RERANKER_WARMUP_BUCKETS = (256, 512, 1024, 2048)
FP8_PARITY_MIN_SPEARMAN = 0.995
FP8_PARITY_MIN_TOP10_OVERLAP = 0.95


@dataclasses.dataclass(frozen=True)
class FunnelConfig:
    """Validated two-stage reranker funnel (`small_model -> primary_model`)."""
    model: str
    revision: str
    license_id: str
    max_tokens: int
    keep: int
    protect: int


def _parse_nonneg_int(raw, field):
    if not raw or not raw.isdigit():
        raise ValueError(f'RERANKER_FUNNEL {field} must be a base-10 integer')
    return int(raw)


def parse_funnel_config(raw, *, primary_model, allowed_models):
    """Parse `RERANKER_FUNNEL=<small_model>:<keep>:<protect>`; unset/empty returns None (off).

    A shorthand preset name from `FUNNEL_PRESETS` (e.g. `qwen3-0.6b-m20`) expands to its validated
    `<small_model>:<keep>:<protect>` triple before the usual strict validation.

    `allowed_models` maps model id -> `(revision, license_id, max_tokens)`. Only compact
    permissive models in `ALLOWED_FUNNEL_MODELS` (e.g. `Qwen/Qwen3-Reranker-0.6B`, ~1.2 GB bf16)
    are accepted so co-loading stays well within the single-H100 VRAM budget.
    """
    if raw is None:
        return None
    if not isinstance(raw, str):
        raise ValueError('RERANKER_FUNNEL must be a string in <model>:<keep>:<protect> format')
    value = raw.strip()
    if not value:
        return None
    value = FUNNEL_PRESETS.get(value.lower(), value)
    parts = value.rsplit(':', 2)
    if len(parts) != 3:
        raise ValueError('RERANKER_FUNNEL must have format <small_model>:<keep>:<protect>')
    small_model, keep_raw, protect_raw = (part.strip() for part in parts)
    if small_model not in ALLOWED_FUNNEL_MODELS or small_model not in allowed_models:
        raise ValueError(
            f'RERANKER_FUNNEL model must be one of {", ".join(ALLOWED_FUNNEL_MODELS)}')
    if small_model == primary_model:
        raise ValueError('RERANKER_FUNNEL small_model must differ from RERANKER_MODEL')
    keep = _parse_nonneg_int(keep_raw, 'keep')
    protect = _parse_nonneg_int(protect_raw, 'protect')
    if not 1 <= keep <= rr.MAX_TEXTS:
        raise ValueError(f'RERANKER_FUNNEL keep must be between 1 and {rr.MAX_TEXTS}')
    if not 0 <= protect <= rr.MAX_TEXTS:
        raise ValueError(f'RERANKER_FUNNEL protect must be between 0 and {rr.MAX_TEXTS}')
    revision, license_id, max_tokens = allowed_models[small_model]
    return FunnelConfig(
        model=small_model,
        revision=revision,
        license_id=license_id,
        max_tokens=max_tokens,
        keep=keep,
        protect=protect,
    )


def tokenizer_fingerprint(tokenizer, *, prefix, suffix, label_ids):
    """Hashable identity of everything the reranker prompt path reads from `tokenizer`, or None.

    Covers the full vocab, added/special tokens, pad id/side, the encoded Qwen prompt prefix and
    suffix, the yes/no label ids, and (when the fast backend exposes it) a SHA-256 of the
    serialized `tokenizer.json`. Two tokenizers with equal fingerprints produce identical
    `input_ids` for every reranker prompt, so a funnel can reuse the primary tokenization. Returns
    None (never share) when the tokenizer cannot expose its vocab.
    """
    get_vocab = getattr(tokenizer, 'get_vocab', None)
    if not callable(get_vocab):
        return None
    try:
        vocab = get_vocab()
        vocab_digest = hashlib.sha256(
            repr(sorted(vocab.items())).encode('utf-8')).hexdigest() if vocab else None
    except (TypeError, ValueError, AttributeError):
        return None
    if vocab_digest is None:
        return None

    def _sorted_items(name):
        value = getattr(tokenizer, name, None)
        value = value() if callable(value) else value
        if isinstance(value, dict):
            return tuple(sorted((str(k), repr(v)) for k, v in value.items()))
        return None if value is None else repr(value)

    json_digest = None
    backend = getattr(tokenizer, 'backend_tokenizer', None)
    to_str = getattr(backend, 'to_str', None)
    if callable(to_str):
        try:
            json_digest = hashlib.sha256(to_str().encode('utf-8')).hexdigest()
        except (TypeError, ValueError, AttributeError, RuntimeError):
            json_digest = None
    return (
        vocab_digest,
        _sorted_items('get_added_vocab'),
        _sorted_items('special_tokens_map'),
        getattr(tokenizer, 'pad_token_id', None),
        getattr(tokenizer, 'padding_side', None),
        tuple(prefix),
        tuple(suffix),
        tuple(label_ids),
        json_digest,
    )


def tokenizers_shareable(primary, candidate, *, primary_ids, candidate_ids):
    """True when `candidate` may be replaced by `primary` (identical fingerprints, none missing).

    `primary_ids` / `candidate_ids` are `(prefix, suffix, label_ids)` encoded by each tokenizer.
    """
    if primary is candidate:
        return True
    left = tokenizer_fingerprint(primary, prefix=primary_ids[0], suffix=primary_ids[1],
                                 label_ids=primary_ids[2])
    right = tokenizer_fingerprint(candidate, prefix=candidate_ids[0], suffix=candidate_ids[1],
                                  label_ids=candidate_ids[2])
    return left is not None and left == right


def _validate_finite_margins(margins, name):
    if not isinstance(margins, (list, tuple)) or any(
            type(value) not in (int, float) or not math.isfinite(value) for value in margins):
        raise ValueError(f'{name} must be a sequence of finite numbers')


def select_funnel_candidates(stage1_margins, keep, protect):
    """Select kept and dropped document indices from Stage-1 margins with head protection.

    For `n <= keep`, every document is kept and none dropped.
    For `n > keep`, `kept = top_k(stage1_margins, keep) union {0, ..., min(protect, n) - 1}`.
    Ties in Stage-1 margins break deterministically by ascending original input index (preserving
    Stage-1 retrieval order). Returned index lists are sorted ascending and partition `0..n-1`.
    """
    _validate_finite_margins(stage1_margins, 'stage1_margins')
    if type(keep) is not int or keep < 1:
        raise ValueError('keep must be a positive integer')
    if type(protect) is not int or protect < 0:
        raise ValueError('protect must be a non-negative integer')
    n = len(stage1_margins)
    if n <= keep:
        return list(range(n)), []
    ranked = sorted(range(n), key=lambda idx: (-stage1_margins[idx], idx))
    kept_set = set(ranked[:keep]) | set(range(min(protect, n)))
    kept_indices = sorted(kept_set)
    dropped_indices = [idx for idx in range(n) if idx not in kept_set]
    return kept_indices, dropped_indices


def merge_funnel_margins(stage1_margins, kept_indices, kept_margins, dropped_indices, *, span=None):
    """Merge Stage-2 margins for kept docs with affine-mapped tail margins for dropped docs.

    Kept documents retain their exact Stage-2 (e.g. 4B) margins. Dropped documents receive an
    order-preserving affine mapping of their Stage-1 (0.6B) margins into
    `[min_kept - 1 - span, min_kept - 1]`, strictly below `min(kept_margins)` so downstream
    z-score blends treat them cleanly as the tail without flipping their relative Stage-1 order.
    """
    _validate_finite_margins(stage1_margins, 'stage1_margins')
    _validate_finite_margins(kept_margins, 'kept_margins')
    if len(kept_indices) != len(kept_margins) or not kept_indices:
        raise ValueError('kept_indices and kept_margins must be non-empty and equal length')
    n = len(stage1_margins)
    if len(kept_indices) + len(dropped_indices) != n:
        raise ValueError('kept_indices and dropped_indices must partition 0..N-1')
    merged = [None] * n
    for idx, margin in zip(kept_indices, kept_margins):
        if type(idx) is not int or not 0 <= idx < n or merged[idx] is not None:
            raise ValueError('kept_indices and dropped_indices must partition 0..N-1')
        merged[idx] = float(margin)
    if not dropped_indices:
        return merged

    min_kept = min(float(m) for m in kept_margins)
    max_kept = max(float(m) for m in kept_margins)
    dropped_scores = []
    for idx in dropped_indices:
        if type(idx) is not int or not 0 <= idx < n or merged[idx] is not None:
            raise ValueError('kept_indices and dropped_indices must partition 0..N-1')
        dropped_scores.append(float(stage1_margins[idx]))

    d_min = min(dropped_scores)
    d_max = max(dropped_scores)
    high = min_kept - 1.0
    if d_max == d_min:
        for idx in dropped_indices:
            merged[idx] = high
        return merged

    if span is None:
        raw_span = d_max - d_min
        kept_span = max(max_kept - min_kept, 1.0)
        # Preserve natural 1:1 Stage-1 logit differences while clamping extreme outliers to
        # kept_span so a single extreme dropped logit cannot distort downstream z-score std.
        effective_span = min(max(raw_span, 1e-3), kept_span)
    else:
        if type(span) not in (int, float) or not math.isfinite(span) or span <= 0:
            raise ValueError('span must be a positive finite number')
        effective_span = float(span)

    low = high - effective_span
    denom = d_max - d_min
    for idx, score in zip(dropped_indices, dropped_scores):
        frac = (score - d_min) / denom
        mapped = low + frac * effective_span
        # Clamp for IEEE-754 rounding at endpoints so mapped stays strictly <= min_kept - 1.
        if mapped > high:
            mapped = high
        elif mapped < low:
            mapped = low
        merged[idx] = mapped
    return merged


class FunnelMetrics:
    """Thread-safe Prometheus counters for Stage-1 -> Stage-2 neural funnel activity."""

    def __init__(self):
        self._lock = threading.Lock()
        self._requests = 0
        self._bypassed = 0
        self._kept_docs = 0
        self._dropped_docs = 0

    def record_funnel(self, kept, dropped):
        with self._lock:
            self._requests += 1
            self._kept_docs += int(kept)
            self._dropped_docs += int(dropped)

    def record_bypass(self, kept):
        with self._lock:
            self._bypassed += 1
            self._kept_docs += int(kept)

    def snapshot(self):
        with self._lock:
            return {
                'requests': self._requests,
                'bypassed': self._bypassed,
                'kept_docs': self._kept_docs,
                'dropped_docs': self._dropped_docs,
            }

    def render_prometheus(self):
        snap = self.snapshot()
        lines = [
            '# HELP reranker_funnel_requests_total Rerank requests processed through the neural funnel.',
            '# TYPE reranker_funnel_requests_total counter',
            f'reranker_funnel_requests_total {snap["requests"]}',
            '# HELP reranker_funnel_bypassed_total Rerank requests that bypassed the funnel (n <= keep).',
            '# TYPE reranker_funnel_bypassed_total counter',
            f'reranker_funnel_bypassed_total {snap["bypassed"]}',
            '# HELP reranker_funnel_kept_docs_total Documents kept for Stage-2 reranking by the neural funnel.',
            '# TYPE reranker_funnel_kept_docs_total counter',
            f'reranker_funnel_kept_docs_total {snap["kept_docs"]}',
            '# HELP reranker_funnel_dropped_docs_total Documents dropped after Stage-1 reranking by the neural funnel.',
            '# TYPE reranker_funnel_dropped_docs_total counter',
            f'reranker_funnel_dropped_docs_total {snap["dropped_docs"]}',
        ]
        return '\n'.join(lines) + '\n'


# --------------------------------------------------------------------------- regional compile helpers


def compile_decoder_layers(model, *, dynamic=True, mode='default', max_recompiles=DEFAULT_COMPILE_MAX_RECOMPILES):
    """Regionally compile transformer decoder blocks with bounded recompiles.

    Compiling decoder layers individually with `mode='default', dynamic=True` (rather than
    whole-model compile) shares the compiled FX graph across identical blocks, keeps cold-start
    compile fast, and avoids graph breaks from dynamic KV-cache management or LM-head slicing in
    the outer model wrapper.
    """
    import torch

    if type(max_recompiles) is not int or max_recompiles < 1:
        raise ValueError('max_recompiles must be a positive integer')
    inner = getattr(model, 'model', None)
    layers = getattr(inner, 'layers', None)
    if layers is None:
        layers = getattr(model, 'layers', None)
    if not layers:
        return 0
    dynamo = getattr(torch, '_dynamo', None)
    dynamo_cfg = getattr(dynamo, 'config', None)
    if dynamo_cfg is not None:
        if hasattr(dynamo_cfg, 'cache_size_limit'):
            dynamo_cfg.cache_size_limit = max_recompiles
        if hasattr(dynamo_cfg, 'recompile_limit'):
            dynamo_cfg.recompile_limit = max_recompiles
    for idx, layer in enumerate(layers):
        compile_method = getattr(layer, 'compile', None)
        if callable(compile_method):
            compile_method(mode=mode, dynamic=dynamic)
        else:
            layers[idx] = torch.compile(layer, mode=mode, dynamic=dynamic)
    return len(layers)


@dataclasses.dataclass(frozen=True)
class GraphBreakReport:
    graph_count: int
    graph_break_count: int
    break_reasons: tuple


def check_decoder_graph_breaks(layer, *args, **kwargs):
    """Run `torch._dynamo.explain` on a decoder block and return its graph-break summary."""
    import torch

    explanation = torch._dynamo.explain(layer)(*args, **kwargs)
    reasons = tuple(str(reason) for reason in (getattr(explanation, 'break_reasons', None) or ()))
    return GraphBreakReport(
        graph_count=int(explanation.graph_count),
        graph_break_count=int(explanation.graph_break_count),
        break_reasons=reasons,
    )


# --------------------------------------------------------------------------- FP8 parity harness (200 EN/FR pairs)


@dataclasses.dataclass(frozen=True)
class ParityFixturePair:
    lang: str
    query_id: str
    query: str
    document: str


@dataclasses.dataclass(frozen=True)
class ParityReport:
    pair_count: int
    spearman: float
    top10_overlap: float
    max_abs_diff: float
    mean_abs_diff: float
    passed: bool
    failures: tuple


# Neutral, encyclopedic EN/FR benchmark specs (5 EN + 5 FR queries, 20 passages each = 200 pairs).
# Each topic defines 4 tiers of passages (direct answer, supporting context, adjacent topic, off-topic)
# so BF16 vs FP8 top-10 overlap and rank correlation are genuinely discriminative across languages.
_PARITY_TOPICS = (
    (
        'en', 'en-astronomy',
        'Why does Mars appear reddish from Earth?',
        (
            'Iron oxide dust covering the Martian regolith absorbs blue light and reflects rusty red wavelengths.',
            'Planetary spectrometers confirm hematite and iron-rich silicate dust give Mars its distinctive red hue.',
            'Global dust storms lift fine oxidized iron particles high into the thin Martian atmosphere for months.',
            'Orbital imagery shows basaltic rock weathered into ferric oxide powder across the Martian plains.',
            'Ancient water activity may have accelerated oxidation of iron minerals on the surface of Mars.',
            'Mars has a thin carbon dioxide atmosphere that scatters red dust particles during seasonal winds.',
            'Telescopes observe seasonal polar ice caps on Mars shrinking during the northern summer.',
            'Olympus Mons on Mars is the tallest shield volcano known in the solar system.',
            'The Perseverance rover collects core samples from Jezero Crater to study ancient lake sediments.',
            'Mars completes one orbit around the Sun every 687 Earth days at an average distance of 228 million km.',
            'Venus appears bright white because dense sulfuric acid clouds reflect most incoming sunlight.',
            'Jupiter displays alternating bands of ammonia clouds shaped by rapid equatorial rotation.',
            'Saturn is encircled by icy rings composed of water ice particles ranging from grains to boulders.',
            'Mercury has a heavily cratered silicate crust and virtually no atmosphere to retain heat.',
            'Lunar mare plains formed when ancient basaltic lava flooded large impact basins on the Moon.',
            'Deep-sea hydrothermal vents support chemosynthetic ecosystems independent of sunlight.',
            'Sourdough fermentation relies on wild yeasts and lactic acid bacteria to leaven bread dough.',
            'String quartets typically pair two violins with one viola and one cello in chamber music.',
            'Suspension bridges transfer deck loads through vertical suspenders to main steel cables.',
            'Deciduous maple trees shed broad leaves in autumn to conserve water during winter frosts.',
        ),
    ),
    (
        'en', 'en-ocean',
        'How do ocean currents regulate coastal climates in Western Europe?',
        (
            'The North Atlantic Current carries warm subtropical surface water northeastward, moderating Western European winters.',
            'Heat released from the warm Gulf Stream extension keeps coastal ports in Norway largely ice-free.',
            'Westerly winds blowing over warm Atlantic waters transport mild maritime air across Ireland and Britain.',
            'Thermohaline circulation drives warm surface flow northward while cold dense water sinks near Greenland.',
            'Ocean thermal inertia narrows seasonal temperature swings along the Atlantic coast compared to inland plains.',
            'Satellite altimetry tracks eddy transport across the North Atlantic gyre and subpolar front.',
            'Sea surface temperature anomalies in the Atlantic influence European winter storm tracks.',
            'Upwelling along eastern ocean boundaries brings nutrient-rich cold water to the surface.',
            'El Nino alters Pacific trade winds and shifts rainfall patterns across the Americas.',
            'Coastal fog frequently develops where warm humid air passes over cool nearshore currents.',
            'Continental interiors experience hotter summers and colder winters due to lower heat capacity of land.',
            'Glacial ice cores preserve trapped air bubbles recording atmospheric carbon dioxide over millennia.',
            'Monsoon systems reverse seasonal wind directions between warming landmasses and adjacent oceans.',
            'Coral reefs thrive in clear shallow tropical seas with stable salinity and warm temperatures.',
            'Tidal bores travel upstream in funnel-shaped estuaries during high spring tides.',
            'Volcanic basalt columns form hexagonal joints as thick lava flows cool slowly.',
            'Honeybees communicate nectar source directions and distances through rhythmic waggle dances.',
            'Acoustic guitars amplify string vibrations through a hollow wooden soundboard and soundhole.',
            'Steam turbines convert high-pressure thermal energy into rotational mechanical power.',
            'Gothic cathedrals employ flying buttresses to support tall stone vaults and stained glass windows.',
        ),
    ),
    (
        'en', 'en-botany',
        'How does photosynthesis convert sunlight into chemical energy in plant leaves?',
        (
            'Chlorophyll molecules inside leaf chloroplasts absorb sunlight to split water and synthesize ATP and NADPH.',
            'During the Calvin cycle, plants fix atmospheric carbon dioxide into glucose using energy from light reactions.',
            'Thylakoid membranes house photosystems I and II that drive electron transport and release oxygen gas.',
            'Stomata on leaf undersides open to admit carbon dioxide needed for carbohydrate production.',
            'Palisade mesophyll cells packed with chloroplasts capture light efficiently near the upper leaf surface.',
            'Accessory pigments such as carotenoids broaden the spectrum of solar wavelengths plants can harvest.',
            'Phloem vessels transport sucrose produced in sunlit leaves down to roots and developing fruits.',
            'Xylem conduits draw water and dissolved minerals upward from soil through transpirational pull.',
            'C4 grasses concentrate carbon dioxide in bundle-sheath cells to limit photorespiration in hot climates.',
            'CAM succulents open stomata at night to store organic acids and minimize daytime water loss.',
            'Cellular respiration in mitochondria breaks down sugars to power growth during darkness.',
            'Mycorrhizal fungi form symbiotic networks with tree roots to exchange phosphorus for plant sugars.',
            'Seed germination begins with water imbibition that activates enzymes mobilizing stored starch.',
            'Pollination transfers pollen grains from anthers to stigmas to initiate flowering plant fertilization.',
            'Tree rings widen during wet growing seasons and narrow during prolonged drought years.',
            'Plate tectonics slowly moves oceanic crust toward subduction zones along continental trenches.',
            'Electric locomotives draw alternating current from overhead catenary wires along electrified tracks.',
            'Pottery kilns vitrify clay glazes at temperatures exceeding twelve hundred degrees Celsius.',
            'Barometers measure atmospheric pressure changes that help forecast approaching weather fronts.',
            'Brass instruments generate sound when a musician buzzes their lips into a cup-shaped mouthpiece.',
        ),
    ),
    (
        'en', 'en-aviation',
        'What aerodynamic forces allow an airplane wing to generate lift?',
        (
            'An airfoil deflects oncoming airflow downward and creates lower pressure above the wing than below, generating lift.',
            'Increasing the wing angle of attack accelerates air over the upper camber and increases upward pressure difference.',
            'Bernoulli pressure reduction along the curved upper surface acts alongside Newtonian downward momentum transfer.',
            'Wing flaps extend during takeoff and landing to enlarge wing camber and sustain lift at slower airspeeds.',
            'Winglets reduce wingtip vortices and induced drag caused by high-pressure air curling around the tip.',
            'When angle of attack exceeds the critical threshold, boundary-layer separation triggers an aerodynamic stall.',
            'Aspect ratio governs the trade-off between glider lift-to-drag efficiency and structural wing stiffness.',
            'Jet engines supply forward thrust that overcomes aerodynamic drag and maintains airflow over the wings.',
            'Ailerons near trailing wingtips deflect differentially to roll an aircraft smoothly into a banked turn.',
            'Horizontal stabilizers and elevators control aircraft pitch stability around the center of gravity.',
            'Turbofan bypass ducts improve fuel efficiency and lower acoustic noise on commercial airliners.',
            'Pressurized aircraft cabins maintain breathable oxygen partial pressure at cruising altitudes above ten km.',
            'Weather radar in the nose cone detects convective precipitation cells ahead of the flight path.',
            'Altimeters derive flight level by comparing static ambient air pressure against a reference datum.',
            'Runway friction grooves channel standing rainwater away from aircraft tires during landing rollout.',
            'Olive oil is extracted mechanically by crushing harvested fruit into paste and centrifuging the liquid.',
            'Earthquakes radiate primary compressional waves faster than secondary shear waves through rock.',
            'Symphony conductors cue tempo and dynamic balance across orchestral sections with a baton.',
            'Compasses align a magnetized needle with the horizontal component of Earth magnetic field.',
            'Hydroelectric dams store gravitational potential energy in elevated reservoirs behind concrete spillways.',
        ),
    ),
    (
        'en', 'en-geology',
        'What causes explosive eruptions in stratovolcanoes along subduction zones?',
        (
            'Viscous silica-rich magma traps dissolved water vapor and gases until high pressure shatters it explosively.',
            'Subducting oceanic slabs release water into the overlying mantle, generating gas-charged andesitic magma.',
            'Rapid decompression in the volcanic conduit causes expanding gas bubbles to fragment magma into ash plumes.',
            'Pyroclastic density currents race down steep stratovolcano flanks when dense ash columns collapse.',
            'Alternating layers of tephra and viscous lava domes build the steep conical profile of composite volcanoes.',
            'Volcanic lightning frequently crackles inside dense ash clouds due to triboelectric charging of tephra.',
            'Seismic swarms and ground inflation often precede magma ascent beneath active arc volcanoes.',
            'Sulfur dioxide emissions from volcanic vents can form stratospheric aerosols that temporarily cool climate.',
            'Shield volcanoes erupt fluid basaltic lava that flows gently over long distances with lower explosivity.',
            'Calderas form when a massive eruption empties an underground magma chamber and the roof collapses.',
            'Mid-ocean ridges create new basaltic crust as tectonic plates pull apart beneath the seafloor.',
            'Geothermal springs heat groundwater circulating near shallow cooling plutons beneath volcanic regions.',
            'Metamorphic gneiss develops banded mineral textures under intense crustal heat and tectonic pressure.',
            'Sedimentary sandstone records ancient desert dunes and river deltas cemented by silica or calcite.',
            'Fossil ammonites serve as index markers for dating marine Mesozoic rock strata.',
            'Sailing yachts tack upwind by angling canvas sails to generate forward aerodynamic force.',
            'Fermented cheese develops distinct flavors as starter cultures and aging caves transform milk proteins.',
            'Bicycles stay balanced through rider steering geometry and gyroscopic wheel stability.',
            'Optical telescopes use parabolic mirrors to gather faint starlight without chromatic aberration.',
            'Origami artists fold uncut square paper sheets into intricate geometric models.',
        ),
    ),
    (
        'fr', 'fr-astronomie',
        'Pourquoi la planete Mars apparait-elle rouge vue depuis la Terre ?',
        (
            'La poussiere d oxyde de fer recouvrant le sol martien absorbe le bleu et reflechit une teinte rouge rouille.',
            'Les spectrometres confirment que l hematite et les oxydes ferriques donnent a Mars sa couleur rougeatre.',
            'Les tempetes de poussiere soulevent des particules riches en fer oxyde dans la fine atmosphere de Mars.',
            'Les sondes orbitales montrent des roches basaltiques alterees en poudre ferrugineuse sur les plaines martiennes.',
            'Une ancienne presence d eau liquide a favorise l oxydation des mineraux ferreux a la surface martienne.',
            'L atmosphere tenue de Mars, riche en dioxyde de carbone, diffuse la poussiere rouge lors des vents saisonniers.',
            'Les calottes polaires martiennes de glace d eau et de dioxyde de carbone varient au fil des saisons.',
            'Olympus Mons sur Mars est le plus grand volcan bouclier observe dans le systeme solaire.',
            'Le rover Perseverance preleve des carottes dans le cratere Jezero pour analyser d anciens sediments lacustres.',
            'Mars accomplit une revolution autour du Soleil en 687 jours terrestres a une distance moyenne de 228 millions de km.',
            'Venus parait blanc brillant car ses epais nuages d acide sulfurique reflechissent la lumiere solaire.',
            'Jupiter presente des bandes paralleles de nuages d ammoniac sculptees par sa rotation rapide.',
            'Saturne possede des anneaux brillants composes de particules de glace d eau de tailles variees.',
            'Mercure montre une croute silicatee couverte de crateres et quasiment depourvue d atmosphere.',
            'Les mers lunaires se sont formees lorsque d anciennes coulees basaltiques ont rempli des bassins d impact.',
            'Les sources hydrothermales abyssales abritent des organismes chimiosynthetiques sans lumiere solaire.',
            'La fermentation au levain associe levures sauvages et bacteries lactiques pour faire lever le pain.',
            'Un quatuor a cordes reunit deux violons, un alto et un violoncelle dans la musique de chambre.',
            'Les ponts suspendus transmettent la charge du tablier aux cables porteurs par des suspentes verticales.',
            'Les erables caducs perdent leurs feuilles en automne afin de limiter les pertes d eau en hiver.',
        ),
    ),
    (
        'fr', 'fr-ocean',
        'Comment les courants oceaniques adoucissent-ils le climat de l Europe de l Ouest ?',
        (
            'La derive nord-atlantique transporte des eaux chaudes subtropicales vers le nord-est et adoucit les hivers europeens.',
            'La chaleur cedee par le prolongement du Gulf Stream maintient les ports norvegiens libres de glace en hiver.',
            'Les vents d ouest rechauffes au contact de l Atlantique apportent un air maritime doux sur les cotes europeennes.',
            'La circulation thermohaline entraine des eaux chaudes en surface vers le nord et plonge des eaux froides pres du Groenland.',
            'L inertie thermique de l ocean reduit l amplitude des temperatures entre l ete et l hiver sur le littoral atlantique.',
            'L altimetrie satellitaire mesure les tourbillons qui transportent la chaleur dans le bassin nord-atlantique.',
            'Les anomalies de temperature de surface de l Atlantique modifient la trajectoire des depressions hivernales.',
            'Les remontees d eau froide profonde enrichissent les cotes en nutriments essentiels au plancton marin.',
            'Le phenomene El Nino inverse les alizes du Pacifique et deplace les zones de precipitations tropicales.',
            'Le brouillard cotier se forme lorsqu une masse d air humide et chaude glisse au-dessus d un courant froid.',
            'Les regions continentales eloignees de la mer connaissent des etes plus chauds et des hivers plus rigoureux.',
            'Les carottes de glace polaire conservent des bulles d air ancien temoignant du climat passe.',
            'La mousson inverse le sens des vents saisonniers entre les continents echauffes et les oceans voisins.',
            'Les recifs coralliens se developpent dans des eaux tropicales claires, chaudes et peu profondes.',
            'Un mascaret remonte certains estuaires en forme d entonnoir lors des grandes marees d equinoxe.',
            'Les orgues basaltiques se fissurent en colonnes hexagonales lors du refroidissement lent de la lave.',
            'Les abeilles indiquent la direction des fleurs par une danse codifiee a l interieur de la ruche.',
            'La guitare acoustique amplifie la vibration des cordes grace a sa table d harmonie et sa caisse creuse.',
            'Les turbines a vapeur convertissent l energie thermique sous pression en mouvement de rotation.',
            'Les cathedrales gothiques utilisent des arcs-boutants pour equilibrer la poussee des voutes en pierre.',
        ),
    ),
    (
        'fr', 'fr-botanique',
        'Comment la photosynthese transforme-t-elle la lumiere solaire en energie chimique dans les feuilles ?',
        (
            'La chlorophylle des chloroplastes capte la lumiere pour casser l eau et produire de l ATP et du NADPH.',
            'Durant le cycle de Calvin, la plante fixe le dioxyde de carbone atmospherique pour synthetiser du glucose.',
            'Les membranes des thylakoides hebergent les photosystemes qui alimentent le transfert d electrons et liberent de l oxygene.',
            'Les stomates situes sous les feuilles s ouvrent pour laisser entrer le dioxyde de carbone necessaire aux sucres.',
            'Les cellules du parenchyme palissadique, riches en chloroplastes, absorbent efficacement le rayonnement solaire.',
            'Les carotenoides completent la chlorophylle en captant des longueurs d onde lumineuses supplementaires.',
            'Le phloeme achemine le saccharose fabrique dans les feuilles vers les racines et les fruits en croissance.',
            'Le xyleme fait monter l eau et les sels mineraux du sol jusqu aux feuilles grace a la transpiration.',
            'Les plantes en C4 concentrent le dioxyde de carbone pour limiter la photorespiration sous climat chaud.',
            'Les plantes grasses de type CAM ouvrent leurs stomates la nuit afin de reduire les pertes d eau diurnes.',
            'La respiration cellulaire dans les mitochondries degrade les glucides pour fournir de l energie la nuit.',
            'Les champignons mycorhiziens echangent des mineraux du sol contre des sucres avec les racines des arbres.',
            'La germination debute par l absorption d eau qui active les enzymes mobilisant les reserves de la graine.',
            'La pollinisation transporte le pollen des etamines vers le pistil pour feconder les plantes a fleurs.',
            'Les cernes des arbres sont plus larges lors des annees humides et plus etroits durant les secheresses.',
            'La tectonique des plaques deplace lentement la croute oceanique vers les fosses de subduction.',
            'Les locomotives electriques captent le courant alternatif sur la catenaire au-dessus des voies ferrees.',
            'Les fours de ceramique vitrifient les emaux argileux a plus de mille deux cents degres Celsius.',
            'Le barometre mesure les variations de pression atmospherique pour anticiper le passage des fronts meteo.',
            'Les cuivres produisent leur son par la vibration des levres du musicien dans une embouchure metallique.',
        ),
    ),
    (
        'fr', 'fr-aviation',
        'Quelles forces aerodynamiques permettent a une aile d avion de produire de la portance ?',
        (
            'Le profil de l aile devie l ecoulement d air vers le bas et cree une depression sur l extrados qui genere la portance.',
            'L augmentation de l angle d incidence accelere l air sur le dessus de l aile et renforce la poussee verticale.',
            'L effet Bernoulli reduit la pression sur la face superieure bombee tout en transferant de la quantite de mouvement vers le bas.',
            'Les volets hypersustentateurs augmentent la courbure de l aile au decollage et a l atterrissage a basse vitesse.',
            'Les ailettes marginales attenuent les tourbillons de bout d aile et diminuent la trainee induite.',
            'Lorsque l angle d incidence depasse le seuil critique, le decollement de la couche limite provoque un decrochage.',
            'Un grand allongement ameliore la finesse aerodynamique des planeurs tout en reduisant la trainee induite.',
            'Les reacteurs fournissent la poussee horizontale qui compense la trainee et maintient la vitesse de l air sur l aile.',
            'Les ailerons en bout d aile s inclinent en sens oppose pour incliner l avion en roulis lors d un virage.',
            'L empennage horizontal et la gouverne de profondeur stabilisent le tangage autour du centre de gravite.',
            'Les turboreacteurs a double flux ameliorent le rendement energetique et reduisent le bruit au decollage.',
            'La pressurisation de la cabine maintient une pression partielle d oxygene confortable a dix kilometres d altitude.',
            'Le radar meteorologique loge dans le nez de l appareil detecte les cellules orageuses sur la route.',
            'L altimetre barometrique determine l altitude de vol a partir de la pression statique exterieure.',
            'Les rainures transversales sur la piste evacuent l eau de pluie pour eviter l aquaplanage des pneus.',
            'L huile d olive vierge est extraite mecaniquement par broyage des fruits puis centrifugation a froid.',
            'Les seismes propagent des ondes primaires de compression plus rapides que les ondes secondaires de cisaillement.',
            'Le chef d orchestre coordonne le tempo et les nuances des pupitres grace a ses gestes precis.',
            'Une boussole aligne son aiguille aimantee sur la composante horizontale du champ magnetique terrestre.',
            'Un barrage hydroelectrique stocke l energie potentielle de l eau en altitude avant de la turbiner.',
        ),
    ),
    (
        'fr', 'fr-geologie',
        'Qu est-ce qui provoque les eruptions explosives des stratovolcans de subduction ?',
        (
            'Un magma riche en silice et tres visqueux emprisonne les gaz volcaniques jusqu a fragmenter violemment sous pression.',
            'La plaque oceanique en subduction libere de l eau dans le manteau, produisant un magma andesitique charge en gaz.',
            'La decompression brutale dans la cheminee dilate les bulles de gaz et pulverise le magma en panache de cendres.',
            'Les nuees ardentes devalent les pentes raides du stratovolcan lorsqu une colonne eruptive dense s effondre.',
            'L empilement de couches de tephras et de domes visqueux edifie le cone escarpe des volcans composites.',
            'Des eclairs volcaniques eclatent dans les nuages de cendres charges d electricite statique par frottement.',
            'Des essaims sismiques et un gonflement du sol annoncent souvent la remontee du magma sous un volcan actif.',
            'Le dioxyde de soufre injecte dans la stratosphere forme des aerosols susceptibles de refroidir le climat.',
            'Les volcans boucliers emettent des laves basaltiques fluides qui s ecoulent loin avec une explosivite faible.',
            'Une caldeira se forme lorsque l effondrement du toit suit la vidange brutale d une chambre magmatique.',
            'Les dorsales medio-oceaniques creent une nouvelle croute basaltique lorsque les plaques tectoniques divergent.',
            'Les sources thermales chauffent les eaux souterraines circulant pres des intrusions magmatiques profondes.',
            'Le gneiss metamorphique presente une foliation marquee sous forte pression et haute temperature crustales.',
            'Le gres sedimentaire conserve la trace d anciennes dunes ou de rivieres cimentees par la silice.',
            'Les ammonites fossiles servent de reperes stratigraphiques pour dater les couches marines du Mesozoique.',
            'Un voilier remonte contre le vent en tirant des bords successifs grace a la portance de ses voiles.',
            'L affinage en cave developpe les aromes des fromages par l action des ferments et de l humidite.',
            'L equilibre d une bicyclette repose sur la geometrie de direction et l effet gyroscopique des roues.',
            'Les telescopes reflecteurs emploient des miroirs paraboliques pour collecter la lumiere sans aberration chromatique.',
            'L origami consiste a plier une feuille carree non decoupee pour creer des formes geometriques variees.',
        ),
    ),
)


def fp8_parity_fixtures():
    """Return the deterministic 200-pair EN/FR fixture set (100 EN + 100 FR) for FP8 parity checks."""
    pairs = []
    for lang, query_id, query, documents in _PARITY_TOPICS:
        for document in documents:
            pairs.append(ParityFixturePair(lang=lang, query_id=query_id, query=query, document=document))
    return pairs


def _average_ranks(values):
    """1-based average ranks with exact mid-rank tie handling."""
    n = len(values)
    indexed = sorted(enumerate(values), key=lambda item: item[1])
    ranks = [0.0] * n
    i = 0
    while i < n:
        j = i + 1
        while j < n and indexed[j][1] == indexed[i][1]:
            j += 1
        avg_rank = 0.5 * ((i + 1) + j)
        for k in range(i, j):
            ranks[indexed[k][0]] = avg_rank
        i = j
    return ranks


def spearman_rank_correlation(xs, ys):
    """Exact Spearman rank correlation coefficient in [-1.0, 1.0] with tie handling."""
    _validate_finite_margins(xs, 'xs')
    _validate_finite_margins(ys, 'ys')
    if len(xs) != len(ys) or len(xs) < 2:
        raise ValueError('xs and ys must have equal length >= 2')
    rx = _average_ranks(xs)
    ry = _average_ranks(ys)
    mean_x = sum(rx) / len(rx)
    mean_y = sum(ry) / len(ry)
    cov = sum((a - mean_x) * (b - mean_y) for a, b in zip(rx, ry))
    var_x = sum((a - mean_x) ** 2 for a in rx)
    var_y = sum((b - mean_y) ** 2 for b in ry)
    if var_x == 0.0 or var_y == 0.0:
        return 1.0 if var_x == 0.0 and var_y == 0.0 else 0.0
    return max(-1.0, min(1.0, cov / math.sqrt(var_x * var_y)))


def top_k_overlap(ref_scores, cand_scores, k=10):
    """Fraction of top-k indices shared between reference and candidate margin vectors."""
    _validate_finite_margins(ref_scores, 'ref_scores')
    _validate_finite_margins(cand_scores, 'cand_scores')
    if len(ref_scores) != len(cand_scores) or not ref_scores:
        raise ValueError('ref_scores and cand_scores must be non-empty and equal length')
    if type(k) is not int or k < 1:
        raise ValueError('k must be a positive integer')
    eff_k = min(k, len(ref_scores))
    ref_top = set(sorted(range(len(ref_scores)), key=lambda i: (-ref_scores[i], i))[:eff_k])
    cand_top = set(sorted(range(len(cand_scores)), key=lambda i: (-cand_scores[i], i))[:eff_k])
    return len(ref_top & cand_top) / eff_k


def evaluate_fp8_parity(bf16_scores, fp8_scores, *, query_ids=None,
                        min_spearman=FP8_PARITY_MIN_SPEARMAN,
                        min_top10_overlap=FP8_PARITY_MIN_TOP10_OVERLAP):
    """Evaluate BF16 vs FP8 margin parity against Spearman >= 0.995 and top-10 overlap >= 0.95."""
    _validate_finite_margins(bf16_scores, 'bf16_scores')
    _validate_finite_margins(fp8_scores, 'fp8_scores')
    n = len(bf16_scores)
    if len(fp8_scores) != n or n < 2:
        raise ValueError('bf16_scores and fp8_scores must have equal length >= 2')
    spearman = spearman_rank_correlation(bf16_scores, fp8_scores)
    if query_ids is not None:
        if len(query_ids) != n:
            raise ValueError('query_ids must match score length')
        grouped = {}
        for idx, qid in enumerate(query_ids):
            grouped.setdefault(qid, []).append(idx)
        overlaps = [
            top_k_overlap([bf16_scores[i] for i in idxs], [fp8_scores[i] for i in idxs], k=10)
            for idxs in grouped.values()
        ]
        overlap = sum(overlaps) / len(overlaps)
    else:
        overlap = top_k_overlap(bf16_scores, fp8_scores, k=10)
    diffs = [abs(float(a) - float(b)) for a, b in zip(bf16_scores, fp8_scores)]
    max_diff = max(diffs)
    mean_diff = sum(diffs) / n
    failures = []
    if spearman < min_spearman:
        failures.append(f'spearman {spearman:.6f} < {min_spearman:.6f}')
    if overlap < min_top10_overlap:
        failures.append(f'top10_overlap {overlap:.4f} < {min_top10_overlap:.4f}')
    return ParityReport(
        pair_count=n,
        spearman=spearman,
        top10_overlap=overlap,
        max_abs_diff=max_diff,
        mean_abs_diff=mean_diff,
        passed=not failures,
        failures=tuple(failures),
    )


def run_fp8_parity_harness(score_bf16, score_fp8, *, fixtures=None,
                           min_spearman=FP8_PARITY_MIN_SPEARMAN,
                           min_top10_overlap=FP8_PARITY_MIN_TOP10_OVERLAP):
    """Score all 200 EN/FR fixture pairs with BF16 and FP8 callables and validate parity.

    Each scorer has signature `scorer(query: str, documents: list[str]) -> list[float]`,
    matching the `/rerank` batch contract per query.
    """
    pairs = fp8_parity_fixtures() if fixtures is None else list(fixtures)
    grouped = {}
    order = []
    for pair in pairs:
        if pair.query_id not in grouped:
            grouped[pair.query_id] = (pair.query, [])
            order.append(pair.query_id)
        grouped[pair.query_id][1].append(pair.document)

    bf16_all = []
    fp8_all = []
    query_ids = []
    for qid in order:
        query, docs = grouped[qid]
        ref_margins = list(score_bf16(query, docs))
        cand_margins = list(score_fp8(query, docs))
        if len(ref_margins) != len(docs) or len(cand_margins) != len(docs):
            raise RuntimeError(f'scorer length mismatch for query {qid}')
        bf16_all.extend(ref_margins)
        fp8_all.extend(cand_margins)
        query_ids.extend([qid] * len(docs))

    return evaluate_fp8_parity(
        bf16_all, fp8_all, query_ids=query_ids,
        min_spearman=min_spearman, min_top10_overlap=min_top10_overlap,
    )
