import { memo, useEffect, useRef, useState } from "react";
import { Camera, Image as ImageIcon, MagnifyingGlass, X } from "@phosphor-icons/react";
import { countLabel, type Modality } from "../../lib/explore";
import { IMAGE_ACCEPT, type VisualQuery } from "../images/useVisualQuery";

const SEARCH_DELAY_MS = 180;

function placeholder(modality: Modality, documents?: number) {
  if (modality === "image") return "Décrire l’image cherchée : un lieu, un objet, une scène…";
  if (modality === "audio") return "Chercher un passage dans les enregistrements";
  if (documents === undefined) return "Chercher dans les documents";
  return `Chercher dans ${countLabel(documents)} document${documents > 1 ? "s" : ""}`;
}

// Keep the draft and its timer local. Only a submitted or settled query
// changes the address and starts a read in the Explorer.
export const ExplorerSearchBar = memo(function ExplorerSearchBar({
  query,
  onCommitQuery,
  visual,
  uploading,
  modality,
  documents,
  clearImage,
  searchFile,
}: {
  query: string;
  onCommitQuery: (query: string) => void;
  visual: VisualQuery | null;
  uploading: boolean;
  modality: Modality;
  documents?: number;
  clearImage: () => void;
  searchFile: (file?: File) => Promise<void>;
}) {
  const [input, setInput] = useState(query);
  const searchField = useRef<HTMLInputElement>(null);
  const fileInput = useRef<HTMLInputElement>(null);
  const timer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  const submitText = () => {
    clearTimeout(timer.current);
    onCommitQuery(input.trim());
  };
  useEffect(() => {
    const typed = input.trim();
    if (typed === query) return;
    timer.current = setTimeout(() => onCommitQuery(typed), SEARCH_DELAY_MS);
    return () => clearTimeout(timer.current);
  }, [input, query, onCommitQuery]);

  return (
    <form
      role="search"
      className="explorer-search"
      data-active={!!input || !!visual || undefined}
      onSubmit={(event) => {
        event.preventDefault();
        submitText();
      }}
    >
      <span className="explorer-search-icon" aria-hidden="true">
        <MagnifyingGlass size={18} />
      </span>
      {visual && (
        <span className="explorer-visual" role="status">
          {visual.previewSrc ? (
            <img src={visual.previewSrc} alt="" className="explorer-visual-thumb" />
          ) : (
            <span className="explorer-visual-thumb">
              <ImageIcon size={14} aria-hidden="true" />
            </span>
          )}
          <span className="explorer-visual-label">
            <span className="explorer-visual-kind">
              {uploading ? "Analyse de l’image…" : visual.kind === "similar" ? "Images similaires à" : "Recherche par image"}
            </span>{" "}
            <span className="explorer-visual-name">{visual.label}</span>
          </span>
          <button
            type="button"
            className="explorer-visual-clear"
            aria-label="Effacer la recherche par image"
            onClick={() => {
              clearImage();
              searchField.current?.focus();
            }}
          >
            <X size={12} aria-hidden="true" />
          </button>
        </span>
      )}
      <input
        id="explorer-search"
        ref={searchField}
        type="search"
        aria-label="Chercher dans les documents"
        placeholder={visual ? "Ou tapez des mots pour chercher par texte" : placeholder(modality, documents)}
        value={input}
        maxLength={500}
        autoComplete="off"
        onChange={(event) => setInput(event.target.value)}
        onKeyDown={(event) => {
          if (event.key === "Escape" && input) {
            event.preventDefault();
            setInput("");
          }
        }}
      />
      {input ? (
        <button
          type="button"
          className="explorer-search-clear"
          onClick={() => {
            setInput("");
            searchField.current?.focus();
          }}
        >
          Effacer
        </button>
      ) : (
        !visual && (
          <kbd className="bar-kbd" aria-hidden="true">
            /
          </kbd>
        )
      )}
      <input
        ref={fileInput}
        type="file"
        accept={IMAGE_ACCEPT}
        className="visually-hidden"
        tabIndex={-1}
        aria-label="Rechercher par image"
        onChange={(event) => {
          const chosen = event.target.files?.[0];
          event.target.value = "";
          if (chosen) void searchFile(chosen);
        }}
      />
      <button
        type="button"
        className="explorer-camera"
        title="Rechercher par image : choisissez ou déposez une photo"
        disabled={uploading}
        onClick={() => fileInput.current?.click()}
      >
        <Camera size={18} aria-hidden="true" />
        <span className="visually-hidden">Rechercher par image</span>
      </button>
    </form>
  );
});
