import axios from 'axios';
import { API_PATHS } from './contracts.js';
import type { ApiError, CommandResult, LedgerCommand, LedgerSnapshot } from './contracts.js';
import { isLedgerCommand, isLedgerSnapshot, isCommandResult } from './validation.js';

type FailureCode = 'CONFIG' | 'INVALID_REQUEST' | 'HTTP' | 'INVALID_RESPONSE' | 'NETWORK' | 'TIMEOUT' | 'ABORTED' | 'BODY_LIMIT';
export class ApiClientError extends Error {
  constructor(readonly code: FailureCode, message: string, readonly status?: number, readonly ambiguousWrite = false) {
    super(message); this.name='ApiClientError';
  }
}
export type ApiClientOptions = { origin: string; timeoutMs?: number; maxResponseBytes?: number; maxRequestBytes?: number; fetchImpl?: typeof fetch };
const statusByCode: Record<ApiError['code'],number> = {INVALID_BODY:400,VALIDATION_FAILED:422,NOT_FOUND:404,CONFLICT:409};
function originOf(value: string) {
  let url: URL;
  try {url=new URL(value);} catch {throw new ApiClientError('CONFIG','Địa chỉ API không hợp lệ.');}
  const local=['localhost','127.0.0.1','[::1]'].includes(url.hostname);
  if((url.protocol!=='https:'&&!(local&&url.protocol==='http:'))||url.username||url.password||url.pathname!=='/'||url.search||url.hash)
    throw new ApiClientError('CONFIG','API phải là HTTPS origin hoặc loopback HTTP trong development.');
  return url.origin;
}
function boundedNumber(value: number, max: number) {
  if(!Number.isSafeInteger(value)||value<1||value>max)throw new ApiClientError('CONFIG','Giới hạn API không hợp lệ.');
  return value;
}
async function readJson(response: Pick<Response,'status'|'headers'|'body'>, limit: number, write: boolean, signal: AbortSignal): Promise<unknown> {
  const fail=(code:FailureCode,message:string)=>new ApiClientError(code,message,response.status,write);
  if(!/^application\/json(?:\s*;|$)/i.test(response.headers.get('content-type')??'')) {
    void response.body?.cancel().catch(()=>{});
    throw fail('INVALID_RESPONSE','Phản hồi API không đúng định dạng JSON.');
  }
  const length=response.headers.get('content-length');
  if(length!==null&&Number(length)>limit) {
    void response.body?.cancel().catch(()=>{});
    throw fail('BODY_LIMIT','Phản hồi API vượt giới hạn.');
  }
  const reader=response.body?.getReader();
  if(!reader)throw fail('INVALID_RESPONSE','API không trả dữ liệu.');
  const decoder=new TextDecoder('utf-8',{fatal:true});
  let size=0, text='';
  const cancel=()=>{void reader.cancel().catch(()=>{});};
  signal.addEventListener('abort',cancel,{once:true});
  try {
    signal.throwIfAborted();
    for(;;) {
      const {done,value}=await reader.read();
      signal.throwIfAborted();
      if(done)break;
      size+=value.byteLength;
      if(size>limit)throw fail('BODY_LIMIT','Phản hồi API vượt giới hạn.');
      text+=decoder.decode(value,{stream:true});
    }
    return JSON.parse(text+decoder.decode()) as unknown;
  } catch(error) {
    void reader.cancel().catch(()=>{});
    if(error instanceof ApiClientError || error instanceof DOMException && (error.name==='AbortError'||error.name==='TimeoutError'))throw error;
    throw fail('INVALID_RESPONSE','Không thể đọc phản hồi JSON từ API.');
  } finally {signal.removeEventListener('abort',cancel);reader.releaseLock();}
}
export function createApiClient(options: ApiClientOptions) {
  const origin=originOf(options.origin);
  const timeout=boundedNumber(options.timeoutMs??10000,120000);
  const maxResponse=boundedNumber(options.maxResponseBytes??5*1024*1024,50*1024*1024);
  const maxRequest=boundedNumber(options.maxRequestBytes??256*1024,5*1024*1024);
  const http=axios.create({adapter:'fetch',responseType:'stream',validateStatus:()=>true,withCredentials:false,withXSRFToken:false,
    maxRedirects:0,fetchOptions:{redirect:'error',cache:'no-store',credentials:'omit'},
    transformRequest:[(data:unknown)=>data],transformResponse:[(data:unknown)=>data]});
  async function request<T>(path: string, command: LedgerCommand|undefined, parse:(body:unknown,status:number)=>T, signal?:AbortSignal):Promise<T>{
    const write=command!==undefined;
    if(signal?.aborted)throw new ApiClientError('ABORTED','Đã hủy yêu cầu.');
    let body: string|undefined;
    if(write) {
      if(!isLedgerCommand(command))throw new ApiClientError('INVALID_REQUEST','Dữ liệu yêu cầu không hợp lệ.');
      body=JSON.stringify(command);
      if(new TextEncoder().encode(body).byteLength>maxRequest)throw new ApiClientError('BODY_LIMIT','Yêu cầu API vượt giới hạn.');
    }
    const controller=new AbortController();
    let timedOut=false,sent=false;
    let rejectCancellation: (reason: ApiClientError)=>void = ()=>{};
    const cancellation=new Promise<never>((_resolve,reject)=>{rejectCancellation=reject;});
    const cancellationError=()=>new ApiClientError(timedOut?'TIMEOUT':'ABORTED',timedOut?'Yêu cầu API quá thời gian.':'Đã hủy yêu cầu.',undefined,write&&sent);
    const cancel=()=>{
      controller.abort(signal?.reason);
      rejectCancellation(cancellationError());
    };
    signal?.addEventListener('abort',cancel,{once:true});
    const timer=setTimeout(()=>{timedOut=true;cancel();},timeout);
    // Race the operation as well as propagating AbortSignal. Some interceptors
    // do not cancel underlying work. Never accept a late response as success.
    const run=async()=>{
      controller.signal.throwIfAborted();
      sent=true;
      // Force one adapter in Node/browser. Preserve the existing cancellation race and
      // test seam; cancel late response bodies even if the adapter rejects afterward.
      const transport:typeof fetch=async(input,init)=>{
        // Axios fetch adapter can override redirect to "manual". Enforce the
        // existing transport policy at the last actual dispatch boundary.
        const req=new Request(input,{...init,redirect:'error',credentials:'omit',cache:'no-store'});
        const result=options.fetchImpl
          ? await options.fetchImpl(req,{signal:req.signal,credentials:req.credentials,redirect:req.redirect,cache:req.cache})
          : await globalThis.fetch(req);
        if(controller.signal.aborted){void result.body?.cancel().catch(()=>{});throw cancellationError();}
        return result;
      };
      const result=await http.request<ReadableStream<Uint8Array>|null>({
        url:origin+path,method:write?'POST':'GET',data:body,
        headers:{accept:'application/json',...(write?{'content-type':'application/json'}:{})},
        signal:controller.signal,env:{fetch:transport}
      });
      const headers=new Headers();
      for(const [name,value] of Object.entries(result.headers)){
        if(value!=null&&value!==false)headers.set(name,Array.isArray(value)?value.join(', '):String(value));
      }
      const response={status:result.status,headers,body:result.data};
      if(controller.signal.aborted){void response.body?.cancel().catch(()=>{});throw cancellationError();}
      if(response.status!==200&&(!write||![400,404,409,422].includes(response.status))){
        void response.body?.cancel().catch(()=>{});
        throw new ApiClientError('HTTP','Yêu cầu API không thành công.',response.status,write);
      }
      const data=await readJson(response,maxResponse,write,controller.signal);
      controller.signal.throwIfAborted();
      return parse(data,response.status);
    };
    try {
      if(signal?.aborted)cancel();
      return await Promise.race([run(),cancellation]);
    }catch(error){
      if(controller.signal.aborted)throw cancellationError();
      if(error instanceof ApiClientError)throw error;
      throw new ApiClientError('NETWORK','Không thể kết nối API.',undefined,write&&sent);
    }finally{
      clearTimeout(timer);signal?.removeEventListener('abort',cancel);
    }
  }
  return {
    read(signal?:AbortSignal):Promise<LedgerSnapshot>{
      return request(API_PATHS.snapshot,undefined,(data,status)=>{
        if(!isLedgerSnapshot(data))throw new ApiClientError('INVALID_RESPONSE','Dữ liệu sổ giao dịch không hợp lệ.',status);
        return data;
      },signal);
    },
    execute(command:LedgerCommand,signal?:AbortSignal):Promise<CommandResult>{
      return request(API_PATHS.commands,command,(data,status)=>{
        if(!isCommandResult(data)||status!==(data.ok?200:statusByCode[data.error.code]))throw new ApiClientError('INVALID_RESPONSE','Kết quả yêu cầu không hợp lệ.',status,true);
        return data;
      },signal);
    }
  };
}
