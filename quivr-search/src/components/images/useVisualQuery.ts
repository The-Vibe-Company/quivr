import { useCallback, useEffect, useMemo, useRef, useState, type DragEvent } from "react";
import { partContentUrl } from "../../lib/explore";
import type { ImageItem } from "../../lib/images";
import { APIError } from "../../lib/search";
import { MAX_IMAGE_BYTES, inferImageType, uploadImage } from "../../lib/upload";

/** The files the image search takes. */
export const IMAGE_ACCEPT = ".jpg,.jpeg,.png,.webp,image/jpeg,image/png,image/webp";

/** An image searched for: one imported, or one of the results ("Similaires"). */
export interface VisualQuery {
  /** Empty while the image imported is on its way. */
  blobId: string;
  label: string;
  previewSrc: string;
  kind: "upload" | "similar";
}

function readAsDataUrl(file: File, readerRef: { current: FileReader | null }): Promise<string> {
  return new Promise((resolve) => {
    readerRef.current?.abort();
    const reader = new FileReader();
    readerRef.current = reader;
    reader.onload = () => {
      if (readerRef.current !== reader) return resolve("");
      resolve(typeof reader.result === "string" && reader.result.startsWith("data:") ? reader.result : "");
    };
    reader.onerror = () => resolve("");
    // A read aborted for a newer file settles too: its search stops there.
    reader.onabort = () => resolve("");
    // Strict CSP (img-src 'self' data:): never URL.createObjectURL / blob:.
    reader.readAsDataURL(file);
  });
}

const hasFiles = (event: DragEvent) => event.dataTransfer.types.includes("Files");

/**
 * The search by image: a file chosen or dropped is sent once as a query
 * image (never stored as a document) and its blob searched for; a result's
 * own image is searched for without sending anything. The thumbnail shown
 * is read in the browser, as a data: URL.
 */
export function useVisualQuery({
  corpus,
  disabled = false,
  onStart,
  onUnauthorized,
}: {
  /** Where the query image is sent. */
  corpus: string;
  /** Suppress page-level drag-and-drop while a modal dialog owns the screen. */
  disabled?: boolean;
  /** A search by image starts: the text search gives way. */
  onStart: () => void;
  onUnauthorized: () => void;
}) {
  const [visual, setVisual] = useState<VisualQuery | null>(null);
  const [uploading, setUploading] = useState(false);
  const [error, setError] = useState("");
  const [dragging, setDragging] = useState(false);
  const readerRef = useRef<FileReader | null>(null);
  const controllerRef = useRef<AbortController | null>(null);
  const dragDepth = useRef(0);
  const start = useRef(onStart);
  start.current = onStart;

  useEffect(
    () => () => {
      readerRef.current?.abort();
      controllerRef.current?.abort();
    },
    [],
  );

  const stopUpload = () => {
    controllerRef.current?.abort();
    controllerRef.current = null;
    setUploading(false);
  };

  const searchFile = useCallback(
    async (file: File | null | undefined) => {
      if (!file) return;
      if (!inferImageType(file)) return setError("Format non pris en charge. Choisissez une image JPEG, PNG ou WebP.");
      if (file.size === 0) return setError("Ce fichier est vide.");
      if (file.size > MAX_IMAGE_BYTES) return setError("Cette image dépasse la taille maximale de 10 Mo.");
      controllerRef.current?.abort();
      const controller = new AbortController();
      controllerRef.current = controller;
      const current = () => !controller.signal.aborted && controllerRef.current === controller;
      setError("");
      setUploading(true);
      start.current();
      const label = file.name || "Image importée";

      // The preview is read in the browser while the image is being uploaded:
      // neither waits for the other, so the Base64 read never delays the send.
      let previewSrc = "";
      let blobId = "";
      let failed = false;
      let previewDone = false;
      let uploadDone = false;
      const show = () => {
        if (current() && !failed) setVisual({ blobId, label, previewSrc, kind: "upload" });
      };
      const finish = () => {
        if (!previewDone || !uploadDone) return;
        if (controllerRef.current === controller) controllerRef.current = null;
      };

      const preview = readAsDataUrl(file, readerRef).then((dataUrl) => {
        previewSrc = dataUrl;
        previewDone = true;
        show();
        finish();
      });
      const upload = uploadImage(file, { mode: "query", corpusId: corpus, signal: controller.signal }).then(
        (uploaded) => {
          blobId = uploaded.blob_id;
          uploadDone = true;
          show();
          if (controllerRef.current === controller) setUploading(false);
          finish();
        },
        (e) => {
          uploadDone = true;
          if (current()) {
            if (e instanceof APIError && e.status === 401) onUnauthorized();
            else {
              failed = true;
              setVisual(null);
              setError(e instanceof Error ? e.message : "L’analyse de l’image a échoué. Réessayez.");
            }
          }
          if (controllerRef.current === controller) setUploading(false);
          finish();
        },
      );

      await Promise.all([preview, upload]);
    },
    [corpus, onUnauthorized],
  );

  const similar = useCallback((item: ImageItem, blobId: string) => {
    stopUpload();
    setError("");
    start.current();
    setVisual({
      blobId,
      label: item.headline,
      previewSrc: partContentUrl(item.record_id, item.version_id, item.media.part_key, "thumbnail"),
      kind: "similar",
    });
  }, []);

  const clear = useCallback(() => {
    stopUpload();
    setVisual(null);
    setError("");
  }, []);

  useEffect(() => {
    if (!disabled) return;
    dragDepth.current = 0;
    setDragging(false);
  }, [disabled]);

  // A file dragged over the page can be dropped anywhere on it; when a modal
  // owns the screen we still preventDefault() so an accidental outside drop
  // never navigates the browser away from Explorer.
  const drop = useMemo(
    () => ({
      onDragEnter: (event: DragEvent) => {
        if (!hasFiles(event)) return;
        event.preventDefault();
        if (disabled) return;
        dragDepth.current += 1;
        setDragging(true);
      },
      onDragOver: (event: DragEvent) => {
        if (!hasFiles(event)) return;
        event.preventDefault();
        event.dataTransfer.dropEffect = disabled ? "none" : "copy";
      },
      onDragLeave: (event: DragEvent) => {
        if (!hasFiles(event)) return;
        event.preventDefault();
        if (disabled) return;
        dragDepth.current = Math.max(0, dragDepth.current - 1);
        if (dragDepth.current === 0) setDragging(false);
      },
      onDrop: (event: DragEvent) => {
        if (!hasFiles(event)) return;
        event.preventDefault();
        dragDepth.current = 0;
        setDragging(false);
        if (disabled) return;
        void searchFile(event.dataTransfer.files?.[0]);
      },
    }),
    [disabled, searchFile],
  );

  const dismissError = useCallback(() => setError(""), []);

  return { visual, uploading, error, dismissError, dragging, drop, searchFile, similar, clear };
}
