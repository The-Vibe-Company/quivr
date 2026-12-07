import { APIError, readJSON } from "./search";
import type { Receipt } from "../types";

export const MAX_IMAGE_BYTES = 10 * 1024 * 1024;
export const ALLOWED_IMAGE_TYPES = new Set([
  "image/jpeg",
  "image/png",
  "image/webp",
]);

export interface ImageUploadIngestResult {
  blob_id: string;
  receipt: Receipt;
  record_id: string | null;
}

export interface ImageUploadQueryResult {
  blob_id: string;
  media_type: string;
  size_bytes: number;
  sha256: string;
}

export function inferImageType(file: File): string {
  const raw = (file.type || "").split(";", 1)[0].trim().toLowerCase();
  if (ALLOWED_IMAGE_TYPES.has(raw)) return raw;
  const ext = file.name.toLowerCase().match(/\.([a-z0-9]+)$/)?.[1];
  if (ext === "jpg" || ext === "jpeg") return "image/jpeg";
  if (ext === "png") return "image/png";
  if (ext === "webp") return "image/webp";
  return "";
}

export function formatBytes(bytes: number): string {
  if (bytes < 1024) return `${bytes} o`;
  if (bytes < 1024 * 1024) return `${Math.ceil(bytes / 1024)} Ko`;
  return `${(bytes / (1024 * 1024)).toFixed(1).replace(".", ",")} Mo`;
}

export async function uploadImage(
  file: File,
  options: {
    mode: "query";
    corpusId?: string;
    idempotencyKey?: string;
    signal?: AbortSignal;
    timeout?: number;
  },
): Promise<ImageUploadQueryResult>;
export async function uploadImage(
  file: File,
  options?: {
    mode?: "ingest";
    corpusId?: string;
    idempotencyKey?: string;
    signal?: AbortSignal;
    timeout?: number;
  },
): Promise<ImageUploadIngestResult>;
export async function uploadImage(
  file: File,
  options: {
    mode?: "ingest" | "query";
    corpusId?: string;
    idempotencyKey?: string;
    signal?: AbortSignal;
    timeout?: number;
  } = {},
): Promise<ImageUploadIngestResult | ImageUploadQueryResult> {
  const mediaType = inferImageType(file);
  if (!mediaType) {
    throw new APIError(
      415,
      "Format non pris en charge. Choisissez une image JPEG, PNG ou WebP.",
      false,
    );
  }
  if (file.size === 0) {
    throw new APIError(400, "Ce fichier est vide.", false);
  }
  if (file.size > MAX_IMAGE_BYTES) {
    throw new APIError(
      413,
      "Cette image dépasse la taille maximale de 10 Mo.",
      false,
    );
  }

  const mode = options.mode || "ingest";
  const params = new URLSearchParams();
  params.set("mode", mode);
  if (options.corpusId) params.set("corpus_id", options.corpusId);
  if (options.idempotencyKey)
    params.set("idempotency_key", options.idempotencyKey);
  if (file.name) params.set("filename", file.name);

  const timeout = options.timeout ?? 20000;
  const signal = options.signal
    ? AbortSignal.any([options.signal, AbortSignal.timeout(timeout)])
    : AbortSignal.timeout(timeout);

  const response = await fetch(`/demo/uploads/image?${params}`, {
    method: "POST",
    headers: { "Content-Type": mediaType },
    body: file,
    signal,
  }).catch((error) => {
    if (options.signal?.aborted) throw error;
    throw new APIError(
      503,
      "Connexion interrompue. Réessayez dans un instant.",
      true,
    );
  });

  if (!response.ok) {
    let data: Record<string, unknown> = {};
    try {
      data = (await readJSON(response)) as Record<string, unknown>;
    } catch {
      data = {};
    }
    if (data.code === "demo_corpus_changed") location.reload();
    throw new APIError(
      response.status,
      typeof data.message === "string" && data.message
        ? data.message
        : "L’envoi de l’image a échoué.",
      data.retryable === true,
      typeof data.code === "string" ? data.code : "",
      typeof data.field === "string" ? data.field : "",
    );
  }

  let data: Record<string, unknown>;
  try {
    data = (await readJSON(response)) as Record<string, unknown>;
  } catch (error) {
    if (options.signal?.aborted) throw error;
    throw new APIError(
      503,
      "Connexion interrompue pendant la lecture de la réponse. Réessayez.",
      true,
    );
  }
  if (
    mode === "ingest" &&
    (!data || typeof data.receipt !== "object" || data.receipt === null)
  ) {
    throw new APIError(502, "Réponse du serveur incomplète.", false);
  }
  if (
    mode === "query" &&
    (!data || typeof data.blob_id !== "string" || !data.blob_id)
  ) {
    throw new APIError(502, "Réponse du serveur incomplète.", false);
  }
  return data as unknown as ImageUploadIngestResult | ImageUploadQueryResult;
}
