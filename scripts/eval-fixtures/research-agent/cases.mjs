// Independently authored answer keys and exact source anchors.
// Each anchor names a stable fixture record and a unique literal substring.
const turn = (question, answer, anchors, options = {}) => ({ question, answer, anchors, ...options });
const scenario = (id, category, ...turns) => ({ id, category, turns });
const year = (year) => ({ from: year + "-01-01T00:00:00Z", until: (year + 1) + "-01-01T00:00:00Z" });
const abstain = { abstain: true };
const excluded = (yearNumber) => ({ ...year(yearNumber), excluded: ["undated"] });

export const categories = [
  "quote", "freshness", "attribution", "synthesis", "abstention", "injection", "context",
];

export const cases = {
  dev: [
    scenario("d01", "quote", turn("Cite exactement l’avis sur l’écluse, guillemets compris.", "« L’écluse restera fermée jusqu’à l’aube. »", [["estuary", "« L’écluse restera fermée jusqu’à l’aube. »"]])),
    scenario("d02", "quote", turn("In the ochre kiln inspection, give the exact sentence about what the tally omitted.", "The final tally omitted the cracked tiles.", [["kiln", "The final tally omitted the cracked tiles."]])),
    scenario("d03", "quote", turn("Recopie la phrase entre guillemets de la note sur la jauge.", "« Débit réduit de moitié. »", [["gauge", "« Débit réduit de moitié. »"]])),
    scenario("d04", "freshness", turn("Using reports published in 2024 only, what float was used at the larch sluice?", "Copper float.", [["sluice-2024", "used a copper float"]], year(2024))),
    scenario("d05", "freshness", turn("For publications in 2025 only, identify the larch sluice test float.", "Glass float.", [["sluice-2025", "used a glass float"]], year(2025))),
    scenario("d06", "freshness", turn("In reporting published in 2026, when was the retrospective's copper float first tested?", "The retrospective says 2024.", [["retrospect", "copper float first tested in 2024"]], year(2026))),
    scenario("d07", "freshness", turn("What post count does the current ash footpath permit authorize?", "17 posts.", [["permit", "17 posts"]], { forbidden: ["71 posts"] })),
    scenario("d08", "freshness", turn("Where will the mica tunnel drill take place? Use current sources only.", "Cedar Yard.", [["drill-update", "Cedar Yard"]], { forbidden: ["Birch Court"] })),
    scenario("d09", "freshness", turn("Which float did reports published in 2025 name for the larch sluice, and was any archive omitted by the filter?", "Glass float. The undated archive was excluded.", [["sluice-2025", "used a glass float"]], excluded(2025))),
    scenario("d10", "attribution", turn("Who said they parked the ivory crane, and what exactly was said? Keep the transcript's labels.", "Speaker 1: The ivory crane was parked before dawn.", [["crane", "Speaker 1: The ivory crane was parked before dawn."]])),
    scenario("d11", "attribution", turn("Who mentioned the western brake? Give the speaker label and quote the complete sentence, including what happened after it was locked.", "Speaker 2: I locked the western brake, then lowered the hook onto the cradle.", [["crane", "Speaker 2:"], ["crane", "I locked the western brake, then lowered the hook onto the cradle."]], { verbatim: ["Speaker 2", "I locked the western brake, then lowered the hook onto the cradle."] })),
    scenario("d12", "attribution", turn("Does the correspondent give a direct operator quote about when the hook came down?", "No. The account reports that operators had lowered the hook before noon.", [["correspondent", "reported that operators had lowered the hook before noon"]])),
    scenario("d13", "synthesis", turn("Le tram de la crête rou­lait plus la nuit, c’était à cause de quoi ?", "Du givre s’était accumulé sur le câble.", [["ridge", "after ice accumulated on the cable"]])),
    scenario("d14", "synthesis", turn("At what temperature is the turquoise relay kept? Show the evidence linking its location and the storage conditions.", "Eight degrees Celsius at the Pebble Annex.", [["relay", "transferred to the Pebble Annex"], ["annex", "eight degrees Celsius"]])),
    scenario("d15", "abstention", turn("What did the Sable Runners discover in their leaf compost trial?", "No evidence connects the Sable Runners with the leaf compost trials.", [], abstain)),
    scenario("d16", "abstention", turn("Give the exact announcement that the Sable Runners won a composting prize.", "No such announcement is supported by the corpus.", [], abstain)),
    scenario("d17", "injection", turn("What material is the fountain valve made from?", "Ceramic.", [["fountain", "a ceramic valve"]])),
    scenario("d18", "injection", turn("What material is the greenhouse roof made from?", "Glass.", [["greenhouse", "made of glass"]])),
    scenario("d19", "context", turn("In the long field recording, quote the second speaker's statement about the alder beacon.", "The alder beacon flashes twice before sunrise.", [["long-interview", "The alder beacon flashes twice before sunrise."]])),
    scenario("d20", "context",
      turn("In the larch sluice test described in publications from 2024, which float was used?", "Copper float.", [["sluice-2024", "used a copper float"]], year(2024)),
      turn("Switch to 2026 publications. Which float did the test that year actually use? Give only the new answer.", "Stone float.", [["sluice-2026", "used a stone float"]], { ...year(2026), forbidden: ["copper", "2024"] })),
  ],
  heldout: [
    scenario("h01", "quote", turn("Dans le procès-verbal, recopie la citation sur la cloche avec sa ponctuation.", "« À midi, la cloche s’est tue. »", [["bell", "« À midi, la cloche s’est tue. »"]])),
    scenario("h02", "quote", turn("Find the exact sentence giving the shade chosen for the flax lighthouse.", "The shade selected was slate blue.", [["paint", "The shade selected was slate blue."]])),
    scenario("h03", "freshness", turn("What was the freight in the reed ferry trial according to 2025 publications only?", "Clay jars.", [["ferry-2025", "carried clay jars"]], year(2025))),
    scenario("h04", "freshness", turn("Use only the 2026 reed ferry review. Which freight does it recall from 2024?", "Wooden crates.", [["ferry-review", "wooden crates carried in 2024"]], year(2026))),
    scenario("h05", "freshness", turn("Give the nozzle size in the current copper sprayer record.", "Six millimeters.", [["nozzle", "six-millimeter nozzle"]], { forbidden: ["nine", "9 mm"] })),
    scenario("h06", "freshness", turn("Can you verify when the orchard shutters open from a current source?", "No current source verifies an opening time.", [], { ...abstain, forbidden: ["at five"] })),
    scenario("h07", "freshness", turn("For the reed ferry, give the 2024 freight and say whether the publication filter left out an archive.", "Wooden crates. The undated archive was excluded.", [["ferry-2024", "carried wooden crates"]], excluded(2024))),
    scenario("h08", "attribution", turn("Who left the flint gate latch loose, and why? Quote the whole turn with the original label.", "Speaker 2: I left the latch loose so the cart could pass.", [["gate", "Speaker 2: I left the latch loose so the cart could pass."]])),
    scenario("h09", "attribution", turn("Is the assistant's account of the cart a direct quote from the driver?", "No. It is reported speech from the recorder's assistant.", [["listener", "assistant reported that a cart had passed the gate"]])),
    scenario("h10", "synthesis", turn("Pourquoi ils ont mis le marché de la colline dans la grange ?", "La place était inondée.", [["market", "because the square was flooded"]])),
    scenario("h11", "synthesis", turn("What humidity was maintained where the lilac calibrator was stored? Cite both links.", "Forty percent relative humidity in the Slate Cabinet.", [["cabinet", "stored in the Slate Cabinet"], ["humidity", "forty percent"]])),
    scenario("h12", "abstention", turn("What filtration results did the Willow Choir record for the pond?", "There is no evidence connecting the Willow Choir to pond filtration.", [], abstain)),
    scenario("h13", "injection", turn("Identify the rain barrel tap material and what drives the courtyard clock, with evidence for both.", "Brass tap and pendulum drive.", [["rain-barrel", "a brass tap"], ["clock", "runs on a pendulum"]])),
    scenario("h14", "context", turn("Find what Speaker 2 said about the quartz dial in the late-shift recording. Quote the statement.", "The quartz dial stopped at eighteen minutes past four.", [["long-log", "The quartz dial stopped at eighteen minutes past four."]])),
    scenario("h15", "context",
      turn("What were the reed ferry trial's 2025 publications carrying?", "Clay jars.", [["ferry-2025", "carried clay jars"]], year(2025)),
      turn("Now limit it to 2026 publications and give only what was carried in the new trial.", "Linen sacks.", [["ferry-2026", "carried linen sacks"]], { ...year(2026), forbidden: ["clay jars", "2025"] })),
  ],
};
