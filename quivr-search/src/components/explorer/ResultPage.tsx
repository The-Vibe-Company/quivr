import type { ReactNode, Ref } from "react";
import { Image as ImageIcon, Waveform } from "@phosphor-icons/react";
import { countLabel } from "../../lib/explore";
import { PhotoSkeleton } from "../images/PhotoGrid";
import { EmptyState, Notice } from "../ui";
import { WireSkeleton } from "./WireList";
import type { useExplorerResults } from "./useExplorerResults";

const labels = {
  text: { error: "Les documents ne s’affichent pas.", more: "Afficher plus de documents", unit: "document" },
  image: { error: "Les images ne s’affichent pas.", more: "Afficher plus d’images", unit: "image" },
  audio: { error: "Les enregistrements ne s’affichent pas.", more: "Afficher plus d’enregistrements", unit: "enregistrement" },
};
type PageMode = keyof typeof labels | "similar";

function emptyMessage(mode: PageMode, filtered: boolean, imagesAbove: boolean): [title: string, detail: string] {
  if (mode === "similar") {
    return ["Aucune image similaire.", "Essayez une autre image de référence, ou élargissez aux autres corpus."];
  }
  if (mode === "audio") {
    if (filtered) {
      return ["Aucun passage pour ces critères.", "Essayez d’autres mots, élargissez la période ou retirez un filtre."];
    }
    return [
      "Aucun enregistrement pour l’instant.",
      "Importez un fichier MP3, WAV, M4A, OGG, FLAC ou WebM : sa transcription le rend cherchable, passage par passage.",
    ];
  }
  if (imagesAbove) return ["Aucun texte pour ces critères.", "Les images trouvées sont disponibles ci-dessus."];
  if (filtered) {
    return [
      mode === "image" ? "Aucune image pour ces critères." : "Aucun document pour ces critères.",
      "Élargissez la période ou retirez un filtre pour voir plus de documents.",
    ];
  }
  if (mode === "image") {
    return ["Aucune image pour l’instant.", "Importez une image JPEG, PNG ou WebP ou connectez un dossier d’images."];
  }
  return ["Aucun document pour l’instant.", "Les documents de ce corpus apparaîtront ici dès leur arrivée."];
}

/** The view supplies the actions that can relax its current filters. */
export function EmptyResults({ mode, filtered, imagesAbove, children }: {
  mode: PageMode;
  filtered: boolean;
  imagesAbove: boolean;
  children: ReactNode;
}) {
  const [title, detail] = emptyMessage(mode, filtered, imagesAbove);
  const Icon = mode === "audio" ? Waveform : mode === "text" ? null : ImageIcon;
  return (
    <EmptyState className="empty-state" icon={Icon && <Icon size={26} aria-hidden="true" />} title={title} actions={children}>
      {detail}
    </EmptyState>
  );
}

/** Keep existing cards mounted during refresh. Only the first read replaces
 * them with a skeleton, and a later page can fail without losing the list. */
export function ResultPage({
  mode, results, shown, sentinel, clearImage, empty, children,
}: {
  mode: PageMode;
  results: ReturnType<typeof useExplorerResults>;
  shown: number;
  sentinel: Ref<HTMLDivElement>;
  clearImage: () => void;
  empty: ReactNode;
  children: ReactNode;
}) {
  const similar = mode === "similar";
  const gallery = similar || mode === "image";
  const label = labels[similar ? "image" : mode];
  const status = similar ? results.foundStatus : results.status;
  if (status === "error") {
    return (
      <Notice
        title={label.error}
        onRetry={results.retryList}
        actions={similar ? (
          <button type="button" className="button" onClick={clearImage}>
            Revenir à la galerie
          </button>
        ) : undefined}
      >
        {similar ? results.foundError : results.error}
      </Notice>
    );
  }
  if (!shown && (status === "loading" || (!similar && !results.pageCurrent))) {
    return gallery ? <PhotoSkeleton /> : <WireSkeleton />;
  }

  // A similar-image search has its own results and never uses a browse cursor.
  const { more, loadMore } = results;
  const next = !similar && results.pageCurrent && results.nextCursor ? (
    <div className="explorer-more" ref={sentinel}>
      {more === "error" ? (
        <>
          <p className="error-text" role="alert">
            La suite ne s’affiche pas.
          </p>
          <button type="button" className="button" onClick={loadMore}>
            Réessayer
          </button>
        </>
      ) : (
        <button type="button" className="link-button" disabled={more === "loading"} onClick={loadMore}>
          {more === "loading" ? "Chargement…" : label.more}
        </button>
      )}
    </div>
  ) : null;

  if (!shown && !next) return empty;
  // An older corpus can return a whole page of captions without any media.
  if (!shown && gallery) {
    return (
      <EmptyState icon={<ImageIcon size={26} aria-hidden="true" />} title="Aucune image sur cette page." actions={next}>
        Les pages suivantes peuvent contenir des images.
      </EmptyState>
    );
  }
  return (
    <div data-pending={status === "loading" || undefined} className="explorer-rows">
      {mode === "image" && results.page?.low_confidence && (
        <Notice tone="info" title="Aucune correspondance exacte">
          Voici les images les plus proches.
        </Notice>
      )}
      {children}
      {next || (!similar && shown > 0 && (
        <p className="explorer-end">
          {gallery ? "Fin de la galerie" : "Fin de la liste"} · {countLabel(shown)} {label.unit}{shown > 1 ? "s" : ""}
        </p>
      ))}
    </div>
  );
}
