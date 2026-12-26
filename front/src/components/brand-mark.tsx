import { FishSymbol } from "lucide-react"

import { cn } from "@/lib/utils"

// The FishOps brand mark. It is a single fish glyph in the brand accent so the
// sidebar header, the public status header, the mobile drawer and the login card
// all render the same logo instead of each picking its own icon.
export function BrandMark({
  className,
  decorative = false,
}: {
  className?: string
  /**
   * Marks the glyph as presentational when adjacent text already names the
   * product, so a screen reader does not announce the logo and the name twice.
   */
  decorative?: boolean
}) {
  return (
    <FishSymbol
      className={cn("size-5 shrink-0 text-brand", className)}
      aria-hidden={decorative ? "true" : undefined}
      role={decorative ? undefined : "img"}
      aria-label={decorative ? undefined : "FishOps"}
    />
  )
}

// Wordmark is the glyph plus the product name, used where the site name is not
// already rendered from Settings (the login card and the status page eyebrow).
export function Wordmark({ className }: { className?: string }) {
  return (
    <span className={cn("inline-flex items-center gap-2 font-semibold", className)}>
      <BrandMark decorative />
      FishOps
    </span>
  )
}
