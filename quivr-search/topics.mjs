// "Sujets du moment": the words and names that come back most in a set of
// titles, counted once per title. Computed by the facade over the titles of
// the period shown (catalog.mjs), never from the browser's latest articles.

const STOPWORDS = new Set(
  (
    "le la les un une des du de d l à a au aux en et ou où pour par sur sous dans avec sans chez " +
    "ce cet cette ces son sa ses leur leurs mon ma mes ton ta tes notre nos votre vos qui que quoi dont " +
    "il elle ils elles on nous vous je tu se ne pas plus moins très trop tout tous toute toutes " +
    "être est sont été était sera seront avoir ont avait fait faire font comme mais donc car si " +
    "après avant entre contre depuis pendant selon vers lors alors aussi encore déjà même autre autres " +
    "deux trois quatre cinq dix cent mille premier première dernier dernière nouveau nouvelle nouveaux nouvelles " +
    "ans an année années jour jours semaine mois fois heure heures quand comment pourquoi combien " +
    "ça cela celui celle ceux celles y va vont peut peuvent doit faut veut dit selon face " +
    "c qu s n j m t lui leur eux là ici bien non oui rien quelque quelques chaque " +
    "annonce annonces acte marge direct vidéo vidéos photos info infos explications témoignages " +
    "affirme affirment estime estiment appel appelle appellent devant demande demandent explique " +
    "réagit raconte dénonce dénoncent souhaite veut veulent reste restent " +
    "the of and to in for on with"
  )
    .split(" ")
    .map((word) => fold(word)),
);

function fold(word) {
  return word.normalize("NFD").replace(/\p{M}/gu, "").toLowerCase();
}

// Words of a title, without elided articles: "l’Espagne" gives "Espagne".
function words(title) {
  return (title.match(/[\p{L}][\p{L}’'-]*/gu) || [])
    .map((w) => w.replace(/^(?:[ldjmntsc]|qu|jusqu|lorsqu|puisqu)['’]/i, "").replace(/['’-]+$/, ""))
    .filter(Boolean);
}

const capital = (word) => /^\p{Lu}/u.test(word);
const acronym = (word) => /^\p{Lu}{2,5}$/u.test(word);

/**
 * The topics of a set of titles, most frequent first: names of two or three
 * capitalised words ("Christa Pike") and single words, each counted once per
 * title. A word met mostly inside a name is not repeated on its own.
 */
export function topics(titles, limit = 8, least = 2) {
  const counts = new Map();
  const add = (label, key, seen) => {
    if (seen.has(key)) return;
    seen.add(key);
    const known = counts.get(key);
    if (!known) counts.set(key, { label, count: 1 });
    else {
      known.count += 1;
      // "lycées" over "Lycées", met first at the start of a title.
      if (!label.includes(" ") && !capital(label) && capital(known.label)) known.label = label;
    }
  };
  for (const title of titles) {
    const seen = new Set();
    const list = words(title).map((word) => ({
      word,
      key: fold(word),
      capital: capital(word),
      acronym: acronym(word),
    }));
    for (let i = 0; i < list.length; i++) {
      const token = list[i];
      // A name: capitalised words in a row ("Christa Pike"), not starting
      // with a word such as "En" or "Le".
      if (token.capital && !token.acronym && !STOPWORDS.has(token.key)) {
        let j = i;
        while (j + 1 < list.length && j - i < 2 && list[j + 1].capital && !list[j + 1].acronym)
          j++;
        if (j > i)
          add(
            list.slice(i, j + 1).map((part) => part.word).join(" "),
            list.slice(i, j + 1).map((part) => part.key).join(" "),
            seen,
          );
      }
      if (!STOPWORDS.has(token.key) && (token.word.length >= 4 || token.acronym))
        add(token.word, token.key, seen);
    }
  }
  const entries = [...counts.entries()];
  const maxNameCount = new Map();
  for (const [key, topic] of entries) {
    if (!key.includes(" ") || topic.count < least) continue;
    for (const word of key.split(" ")) {
      const known = maxNameCount.get(word);
      if (known === undefined || topic.count > known) maxNameCount.set(word, topic.count);
    }
  }
  return entries
    .filter(([key, topic]) => {
      if (topic.count < least) return false;
      if (key.includes(" ")) return true;
      // A word met mostly inside a name is left to the name.
      return !(maxNameCount.get(key) * 2 > topic.count);
    })
    .map(([, topic]) => topic)
    .sort((a, b) => b.count - a.count || a.label.localeCompare(b.label, "fr"))
    .slice(0, limit);
}
