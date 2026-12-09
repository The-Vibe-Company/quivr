import { FeatherFillIcon } from "./RailIcons";

/**
 * Lockup de marque : pastille accentuée + nom du produit.
 * « Quivr » porte la marque, « Search » qualifie l’outil.
 */
export function Brand() {
  return (
    <>
      <span className="brand-badge">
        <FeatherFillIcon className="brand-badge-icon" />
      </span>
      <span className="brand-text">
        Quivr <span>Search</span>
      </span>
    </>
  );
}
