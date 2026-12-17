import { z } from 'zod';
import type { ApiError, CommandResult, LedgerCommand, LedgerSnapshot } from './contracts.js';
import { validDate } from '../components/transactions/transaction-utils.js';

// JSON wire boundary: reject non-plain objects, unsafe property names and deeply
// nested input before schema validation. Never coerce or mutate the caller's value.
// The HTTP layer independently caps request/response bytes before JSON parsing.
function plainJson(value:unknown, depth=0):boolean {
  if(depth>20)return false;
  if(value===undefined||value===null||typeof value==='string'||typeof value==='boolean'||typeof value==='number')return true;
  if(Array.isArray(value))return value.every(item=>plainJson(item,depth+1));
  if(typeof value!=='object'||!(Object.getPrototypeOf(value)===Object.prototype||Object.getPrototypeOf(value)===null))return false;
  return Object.entries(value).every(([key,child])=>!['__proto__','constructor','prototype'].includes(key)&&plainJson(child,depth+1));
}
const id=z.string().min(1).max(200).regex(/^[A-Za-z0-9][A-Za-z0-9:._-]*$/).refine(value=>!['constructor','prototype','__proto__'].includes(value));
const ref=z.union([z.literal(''),id]);
const int=z.number().int();
const positive=int.positive(), nonnegative=int.nonnegative();
const date=z.string().refine(validDate), optionalDate=z.union([z.literal(''),date]);
const tone=z.enum(['green','blue','oat','amber','pink','neutral']);
const accountIcons = ['Banknote','Landmark','Smartphone','Wallet','CreditCard','Coins','Briefcase','Gift','TrendingUp','House'] as const;
const categoryIcons = ['Utensils','Coffee','Cookie','House','Zap','Wifi','Car','Fuel','ParkingSquare','ShoppingBag','Shirt','Package','Laptop','HeartPulse','Dumbbell','BookOpen','GraduationCap','Gamepad2','Plane','Calendar','User','Users','Gift','PawPrint','Wallet','CreditCard','Briefcase','TrendingUp','Coins','Banknote'] as const;
const accountDraftSchema=z.strictObject({label:z.string().max(80).refine(value=>!!value.trim()),type:z.enum(['cash','bank','ewallet']),openingBalance:int,icon:z.enum(accountIcons),tone,note:z.string()});
const accountSchema=accountDraftSchema.extend({id,serial:positive,archived:z.boolean().optional()});
const categorySchema=z.strictObject({id,type:z.enum(['income','expense']),parentId:id.nullable(),value:z.string(),icon:z.enum(categoryIcons),tone,order:int,archived:z.boolean()});
const transactionFields={kind:z.enum(['income','expense','transfer']),amount:positive,account:id,target:ref,category:ref,fee:nonnegative,feeCategory:ref,note:z.string()};
const transactionSchema=z.strictObject({...transactionFields,date});
const ruleSchema=z.strictObject({...transactionFields,id,interval:positive,unit:z.enum(['day','week','month','year']),start:date,end:optionalDate});
const categoryChangeSchema=z.discriminatedUnion('action',[
  z.strictObject({action:z.literal('save'),record:categorySchema}),
  z.strictObject({action:z.literal('move'),id,parentId:id}),
  z.strictObject({action:z.literal('reorder'),id,targetId:id}),
  z.strictObject({action:z.enum(['archive','restore','delete']),id}),
]);
const ruleActionSchema=z.discriminatedUnion('type',[
  z.strictObject({type:z.literal('create'),rule:ruleSchema,selected:z.array(date).max(5000)}),
  z.strictObject({type:z.literal('edit'),rule:ruleSchema}),
  z.strictObject({type:z.enum(['pause','resume','delete']),id}),
]);
export const ledgerCommandSchema=z.discriminatedUnion('type',[
  z.strictObject({type:z.literal('account.save'),id:id.optional(),draft:accountDraftSchema}),
  z.strictObject({type:z.literal('account.action'),id,action:z.enum(['archive','restore','delete'])}),
  z.strictObject({type:z.literal('category.change'),change:categoryChangeSchema}),
  z.strictObject({type:z.literal('transaction.save'),id,originalId:id.optional(),draft:transactionSchema}),
  z.strictObject({type:z.literal('transaction.delete'),id}),
  z.strictObject({type:z.literal('adjustment.save'),id,originalId:id.optional(),account:id,delta:int.refine(value=>value!==0),note:z.string()}),
  z.strictObject({type:z.literal('rule.action'),action:ruleActionSchema}),
  z.strictObject({type:z.literal('recurring.sync')}),
]) satisfies z.ZodType<LedgerCommand>;
const txDtoSchema=z.strictObject({id,name:z.string(),kind:z.enum(['expense','income','transfer','adjustment']),account:id,amount:int.refine(value=>value!==0),date,icon:z.enum([...categoryIcons,'ArrowLeftRight','SlidersHorizontal']),note:z.string().optional(),categoryId:id.optional(),source:id.optional(),target:id.optional(),fee:nonnegative.optional(),feeCategoryId:id.optional()})
  .refine(value=>value.kind==='expense'?value.amount<0:value.kind==='adjustment'||value.amount>0);
const ruleDtoSchema=ruleSchema.extend({status:z.enum(['active','paused','ended']),next:optionalDate,generated:z.array(z.strictObject({date,transactionId:id}))});
export const ledgerSnapshotSchema=z.strictObject({version:z.literal('v1'),revision:nonnegative,businessDay:date,accounts:z.array(accountSchema),categories:z.array(categorySchema),transactions:z.array(txDtoSchema),rules:z.array(ruleDtoSchema),recurringErrors:z.array(z.strictObject({id,message:z.string()})),balances:z.record(id,int),totals:z.strictObject({income:nonnegative,expense:nonnegative})}) satisfies z.ZodType<LedgerSnapshot>;
export const apiErrorSchema=z.strictObject({code:z.enum(['INVALID_BODY','VALIDATION_FAILED','NOT_FOUND','CONFLICT']),message:z.string().refine(value=>!!value.trim()),fieldErrors:z.record(id,z.string()).optional()}) satisfies z.ZodType<ApiError>;
export const commandResultSchema=z.discriminatedUnion('ok',[
  z.strictObject({ok:z.literal(true),data:ledgerSnapshotSchema,accountId:id.optional()}),
  z.strictObject({ok:z.literal(false),error:apiErrorSchema}),
]) satisfies z.ZodType<CommandResult>;

// Keep the existing predicate contract: validate but return the original value to
// consumers. In particular, do not reorder fields in the revision comparison.
export function isLedgerCommand(value:unknown):value is LedgerCommand{return plainJson(value)&&ledgerCommandSchema.safeParse(value).success;}
export function isLedgerSnapshot(value:unknown):value is LedgerSnapshot{return plainJson(value)&&ledgerSnapshotSchema.safeParse(value).success;}
export function isApiError(value:unknown):value is ApiError{return plainJson(value)&&apiErrorSchema.safeParse(value).success;}
export function isCommandResult(value:unknown):value is CommandResult{return plainJson(value)&&commandResultSchema.safeParse(value).success;}
