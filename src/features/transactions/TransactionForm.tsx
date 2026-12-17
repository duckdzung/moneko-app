import { useId } from 'react';
import type { FormEvent, RefObject } from 'react';
import { X, Info, Check } from 'lucide-react';
import { Button, Textarea, Alert, IconButton } from '@/shared/ui/Controls';
import { DialogSurface } from '@/shared/ui/DialogSurface';
import { AccountSelector, CategorySelector } from '@/shared/business/Selectors';
import { AmountInput } from '@/shared/business/AmountInput';
import { DateInput } from '@/shared/business/DateInput';
import { TransactionTypeSelector } from '@/shared/business/TransactionTypeSelector';
import { useLocale } from '@/shared/i18n/locale';
import { businessDate as localDate } from '@/components/transactions/transaction-utils';
import { rowKind } from '@/components/accounts/account-utils';
import type { PrototypeAccount } from '@/components/accounts/AccountForms';
import type { CategoryNode } from '@/shared/business/Selectors';
import type { HistoryRow } from '@/shared/business/prototype-view-types';
import type { getCategoryDirectory } from '@/components/categories/category-directory';
import { transactionCopy, transactionErrorMessage } from './transaction-copy';
import type { TransactionFormError } from './transaction-copy';

type CategoryOption=ReturnType<typeof getCategoryDirectory>['allHistoryCats'][number];
type SetField=(value:string)=>void;
export type TransactionFormProps={
  close:()=>void; save:(event:FormEvent)=>Promise<void>; saving:boolean;
  formMode:'create'|'edit'|'duplicate'; transactionClose:RefObject<HTMLButtonElement|null>;
  kind:string; accountOptions:PrototypeAccount[]; editing:HistoryRow|null;
  setKind:SetField; setCategory:SetField; clearError:()=>void;
  amountRef:RefObject<HTMLInputElement|null>; amount:string; setAmount:SetField; error:TransactionFormError|null;
  account:string; setAccount:SetField; target:string; setTarget:SetField;
  fee:string; setFee:SetField; feeItem:CategoryOption|undefined; feeReplacement:boolean;
  feeCategory:string; expenses:CategoryNode[]; setFeeCategory:SetField; category:string; incomes:CategoryNode[];
  suggestions:CategoryOption[]; insufficient:boolean; available:number;
  date:string; setDate:SetField; note:string; setNote:SetField;
};

export function TransactionForm({
  close, save, saving, formMode, transactionClose, kind, accountOptions, editing, setKind, setCategory, clearError,
  amountRef, amount, setAmount, error, account, setAccount, target, setTarget, fee, setFee, feeItem, feeReplacement,
  feeCategory, expenses, setFeeCategory, category, incomes, suggestions, insufficient, available, date, setDate, note, setNote,
}: TransactionFormProps) {
  const locale = useLocale();
  const copy = transactionCopy[locale];
  const id = useId();
  const transferDisabled = accountOptions.length < 2;
  const invalidAmount = !!error && (!Number.isSafeInteger(Number(amount)) || Number(amount) <= 0);
  const numberFormat = new Intl.NumberFormat(locale === 'en' ? 'en-US' : 'vi-VN');
  const money = (value: number) => `${numberFormat.format(value)} ₫`;
  const groupSeparator = locale === 'en' ? ',' : '.';
  const accountPickerCopy = { placeholder: copy.accountPlaceholder, emptyLabel: copy.noSuitableAccount };
  const quickDates = [[0, copy.today], [-1, copy.yesterday]] as const;
  const actions = <>
    {error && <Alert>{transactionErrorMessage(locale, error)}</Alert>}
    <Button variant="primary" type="submit" loading={saving}>{saving ? copy.saving : copy.save}</Button>
  </>;
  const compactActions = formMode === 'create' ? actions : undefined;

  return (
    <DialogSurface kind="form" lang={locale} aria-labelledby="mk-title" onDismiss={close} onSubmit={save} manageFocus={false} busy={saving} compactActions={compactActions}>
      <div className="mk-section">
        <h2 id="mk-title">{copy.titles[formMode]}</h2>
        <IconButton ref={transactionClose} aria-label={copy.close} onClick={close}><X aria-hidden /></IconButton>
      </div>
      <TransactionTypeSelector
        value={kind}
        labels={copy.types}
        label={copy.type}
        describedBy={transferDisabled ? `${id}-transfer-hint` : undefined}
        transferDisabled={transferDisabled}
        allowed={formMode === 'edit' && editing ? rowKind(editing) === 'transfer' ? ['transfer'] : ['expense', 'income'] : undefined}
        onChange={value => { setKind(value); setCategory(''); clearError(); }}
      />
      {transferDisabled && <small id={`${id}-transfer-hint`}>{copy.transferNeedsAccounts}</small>}
      <label className="mk-amount-box">
        {copy.amount}
        <div className={'mk-amount-field ' + (kind === 'expense' ? 'redText' : kind === 'income' ? 'greenText' : '')}>
          <AmountInput
            ref={amountRef}
            aria-label={copy.amount}
            aria-invalid={invalidAmount || undefined}
            aria-describedby={invalidAmount ? `${id}-amount-error` : undefined}
            digits={amount}
            groupSeparator={groupSeparator}
            onDigitsChange={digits => { setAmount(digits); clearError(); }}
            onFocus={event => event.target.select()}
            placeholder="0"
            maxLength={21}
          />
          <span aria-hidden>₫</span>
        </div>
        {invalidAmount && <small id={`${id}-amount-error`} className="redText">{copy.amountError}</small>}
      </label>
      <AccountSelector
        {...accountPickerCopy}
        label={kind === 'transfer' ? copy.source : copy.account}
        value={account}
        options={accountOptions}
        onChange={value => {
          setAccount(value);
          if (value === target) setTarget(formMode === 'duplicate' ? '' : accountOptions.find(option => option.value !== value)?.value ?? '');
        }}
      />
      {kind === 'transfer' ? (
        <>
          <AccountSelector {...accountPickerCopy} label={copy.target} value={target} options={accountOptions.filter(option => option.value !== account)} onChange={setTarget} />
          <label>{copy.fee}<AmountInput placeholder="0 ₫" digits={fee} onDigitsChange={setFee} groupSeparator={groupSeparator} /></label>
          {Number(fee) > 0 && (
            <div className="mk-fee-info">
              {feeItem && !feeReplacement
                ? <span>{copy.feeCategory}: {feeItem.path}{feeItem.archived ? ` · ${copy.category.archived}` : ''}</span>
                : <CategorySelector copy={copy.category} label={copy.feeCategory} retainedId={formMode === 'edit' ? editing?.feeCategoryId : undefined} value={feeCategory} groups={expenses} onChange={setFeeCategory} />}
              <b>{copy.totalDebit(money(Number(amount || 0) + Number(fee)))}</b>
            </div>
          )}
        </>
      ) : (
        <>
          <CategorySelector
            copy={copy.category}
            retainedId={formMode === 'edit' && editing && rowKind(editing) === kind ? editing.categoryId : undefined}
            key={kind}
            value={category}
            groups={kind === 'income' ? incomes : expenses}
            onChange={setCategory}
          />
          {formMode === 'create' && suggestions.length > 0 && (
            <div className="mk-recent">
              <div className="mk-recent-label">{copy.recent}</div>
              <div className="mk-recent-grid">
                {suggestions.map(option => (
                  <button key={option.id} type="button" aria-pressed={category === option.id} className={'mk-recent-item ' + (category === option.id ? 'chosen' : '')} onClick={() => setCategory(option.id)}>
                    <span className={'mk-select-icon ' + option.tone}><option.Icon size={18} aria-hidden /></span>
                    <b>{option.value}</b>
                    {option.path !== option.value && <small>{option.path.split(' / ')[0]}</small>}
                    {category === option.id && <Check size={14} className="mk-recent-check" aria-hidden />}
                  </button>
                ))}
              </div>
            </div>
          )}
        </>
      )}
      {insufficient && <div className="mk-warning" role="status"><Info size={18} aria-hidden /><span>{copy.negativeBalance(money(available))}</span></div>}
      <label>{copy.date}<DateInput value={date} onChange={event => setDate(event.target.value)} /></label>
      <div className="mk-quick-date">
        {quickDates.map(([offset, label]) => {
          const value = localDate(offset);
          return <button type="button" key={offset} aria-pressed={date === value} className={date === value ? 'chosen' : ''} onClick={() => setDate(localDate(offset))}>{label}</button>;
        })}
      </div>
      <label>{copy.note}<Textarea value={note} onChange={event => setNote(event.target.value)} rows={2} /></label>
      {!compactActions && actions}
    </DialogSurface>
  );
}
