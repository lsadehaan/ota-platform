import * as React from "react"
import { Slot } from "@radix-ui/react-slot"
import { cva, type VariantProps } from "class-variance-authority"

import { cn } from "@/lib/utils"

const buttonVariants = cva(
  "inline-flex items-center justify-center whitespace-nowrap rounded-full border text-sm font-medium transition-colors disabled:pointer-events-none disabled:opacity-55",
  {
    variants: {
      variant: {
        default: "border-info bg-accent text-info hover:text-[var(--c-accent-2)]",
        destructive: "border-crit bg-crit-bg text-crit-text hover:text-foreground",
        outline: "border-line2 bg-transparent text-foreground hover:border-info hover:text-[var(--c-accent-2)]",
        secondary: "border-line2 bg-well text-foreground hover:border-info",
        ghost: "border-transparent text-muted-foreground hover:bg-well hover:text-foreground",
        link: "border-transparent text-info underline-offset-4 hover:underline",
      },
      size: {
        default: "h-9 px-4",
        sm: "h-8 px-3 text-xs",
        lg: "h-10 px-6",
        icon: "h-9 w-9",
      },
    },
    defaultVariants: {
      variant: "default",
      size: "default",
    },
  }
)

export interface ButtonProps
  extends React.ButtonHTMLAttributes<HTMLButtonElement>,
    VariantProps<typeof buttonVariants> {
  asChild?: boolean
}

const Button = React.forwardRef<HTMLButtonElement, ButtonProps>(
  ({ className, variant, size, asChild = false, ...props }, ref) => {
    const Comp = asChild ? Slot : "button"
    return (
      <Comp
        className={cn(buttonVariants({ variant, size, className }))}
        ref={ref}
        {...props}
      />
    )
  }
)
Button.displayName = "Button"

export { Button, buttonVariants }
