import { Check, ChevronDown, Minus } from 'lucide-react'
import { DropdownMenu } from 'radix-ui'
import { useTranslation } from 'react-i18next'
import { cn } from '@/lib/utils'

interface UsageFilterMultiSelectProps {
  label: string
  options: { value: string; label: string }[]
  values: readonly string[]
  active: boolean
  onChange: (values: string[]) => void
}

export default function UsageFilterMultiSelect({
  label,
  options,
  values,
  active,
  onChange,
}: UsageFilterMultiSelectProps) {
  const { t } = useTranslation()
  const all = values.length === options.length
  const single = values.length === 1 ? options.find((option) => option.value === values[0]) : undefined
  const itemClass = 'flex min-h-8 cursor-pointer items-center gap-2 rounded-md px-2 py-1.5 text-sm outline-none data-[highlighted]:bg-accent'

  return (
    <DropdownMenu.Root modal={false}>
      <DropdownMenu.Trigger
        type="button"
        aria-label={label}
        className={cn(
          'flex h-8 w-full min-w-0 items-center justify-between gap-2 rounded-lg border bg-background px-2.5 text-left text-[13px] hover:bg-accent focus-visible:ring-2 focus-visible:ring-ring',
          active ? 'border-primary/45 text-primary' : 'border-border text-foreground',
        )}
      >
        <span className="truncate">{single ? single.label : label}</span>
        <span className="flex shrink-0 items-center gap-1.5">
          {!all && !single && <span className="text-xs tabular-nums">{values.length}/{options.length}</span>}
          <ChevronDown aria-hidden="true" className="size-3.5 opacity-60" />
        </span>
      </DropdownMenu.Trigger>
      <DropdownMenu.Portal>
        <DropdownMenu.Content
          align="start"
          sideOffset={4}
          collisionPadding={8}
          className="z-[200] max-h-[var(--radix-dropdown-menu-content-available-height)] min-w-[var(--radix-dropdown-menu-trigger-width)] overflow-y-auto rounded-lg border border-border bg-popover p-1 text-popover-foreground shadow-md"
        >
          <DropdownMenu.CheckboxItem
            checked={all ? true : values.length > 0 ? 'indeterminate' : false}
            onCheckedChange={(checked) => onChange(checked ? options.map((option) => option.value) : [])}
            onSelect={(event) => event.preventDefault()}
            className={itemClass}
          >
            <span className="grid size-4 place-items-center">
              <DropdownMenu.ItemIndicator>
                {all ? <Check aria-hidden="true" className="size-3.5" /> : <Minus aria-hidden="true" className="size-3.5" />}
              </DropdownMenu.ItemIndicator>
            </span>
            {t('usage.filterSelectAll')}
          </DropdownMenu.CheckboxItem>
          <DropdownMenu.Separator className="my-1 h-px bg-border" />
          {options.map((option) => (
            <DropdownMenu.CheckboxItem
              key={option.value}
              checked={values.includes(option.value)}
              onCheckedChange={(checked) => onChange(checked
                ? [...values, option.value]
                : values.filter((value) => value !== option.value))}
              onSelect={(event) => event.preventDefault()}
              className={itemClass}
            >
              <span className="grid size-4 place-items-center">
                <DropdownMenu.ItemIndicator><Check aria-hidden="true" className="size-3.5" /></DropdownMenu.ItemIndicator>
              </span>
              {option.label}
            </DropdownMenu.CheckboxItem>
          ))}
        </DropdownMenu.Content>
      </DropdownMenu.Portal>
    </DropdownMenu.Root>
  )
}
