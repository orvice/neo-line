import { Monitor, Moon, Sun } from "lucide-react"

import { Button } from "@/components/ui/button"
import { useTheme } from "@/lib/theme"

const themeOrder = ["light", "dark", "system"] as const
const themeIcon = { light: Sun, dark: Moon, system: Monitor }
const themeLabel = { light: "浅色", dark: "深色", system: "跟随系统" }

// Shared by the public status header and the console top bar so both modes
// cycle the theme the same way.
export function ThemeToggle() {
  const { theme, setTheme } = useTheme()
  const Icon = themeIcon[theme]
  const next = themeOrder[(themeOrder.indexOf(theme) + 1) % themeOrder.length]
  return (
    <Button
      variant="ghost"
      size="icon"
      onClick={() => setTheme(next)}
      title={`主题：${themeLabel[theme]}（点击切换）`}
      aria-label={`切换主题，当前${themeLabel[theme]}`}
      className="shrink-0"
    >
      <Icon className="size-4" />
    </Button>
  )
}
