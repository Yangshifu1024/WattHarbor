"""隔离 TLS 夹具。不接触商户、真实证书或支付。"""
from datetime import datetime, timedelta, timezone
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlsplit
from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import rsa, padding
from cryptography.hazmat.primitives.ciphers.aead import AESGCM
from cryptography.x509.oid import NameOID
from pathlib import Path
import base64, ipaddress, json, os, re, ssl, time

path = Path(os.environ['WH_WECHAT_LOCAL'])
now = datetime.now(timezone.utc)
good_until = now + timedelta(days=7)
def key():
    return rsa.generate_private_key(public_exponent=65537,key_size=2048)
def certificate(subject, private, issuer, signer, serial, tls=False, ca=False):
    nam = lambda value:x509.Name([x509.NameAttribute(NameOID.COMMON_NAME,value)])
    builder = (x509.CertificateBuilder().subject_name(nam(subject)).issuer_name(nam(issuer))
        .public_key(private.public_key()).serial_number(serial)
        .not_valid_before(now-timedelta(days=1)).not_valid_after(good_until)
        .add_extension(x509.BasicConstraints(ca=ca,path_length=None),critical=True))
    if tls:
        builder=builder.add_extension(x509.SubjectAlternativeName([x509.IPAddress(ipaddress.ip_address("127.0.0.1"))]),critical=False)
    return builder.sign(signer,hashes.SHA256()).public_bytes(serialization.Encoding.PEM)
def save_key(key, filename):
    (path/filename).write_bytes(key.private_bytes(serialization.Encoding.PEM,serialization.PrivateFormat.PKCS8,serialization.NoEncryption()))

merchant=key()
ca=key()
tls=key()
v1=key()
v2=key()
save_key(merchant,'merchant-key.pem')
save_key(tls,'server-key.pem')
(path/'ca.pem').write_bytes(certificate('WattHarbor test CA',ca,'WattHarbor test CA',ca,123,ca=True))
(path/'server.pem').write_bytes(certificate('localhost',tls,'WattHarbor test CA',ca,124,tls=True))
platform={
    '1ABC': (v1,certificate('WeChat mock signing one',v1,'WeChat mock signing one',v1,0x1ABC)),
    '2DEF': (v2,certificate('WeChat mock signing two',v2,'WeChat mock signing two',v2,0x2DEF)),
}
key_bytes=b'0123456789abcdef0123456789abcdef'
json_bytes=lambda value: json.dumps(value,separators=(',',':')).encode()

def certificate_response(serial):
    _, pem=platform[serial]
    nonce=b'certnonce123' if serial=='1ABC' else b'certnonce456'
    cipher=AESGCM(key_bytes).encrypt(nonce,pem,b'certificate')
    return {
        'serial_no':serial,
        'effective_time':(now-timedelta(hours=1)).isoformat(),
        'expire_time':good_until.isoformat(),
        'encrypt_certificate':{'algorithm':'AEAD_AES_256_GCM','associated_data':'certificate',
          'nonce':nonce.decode(),'ciphertext':base64.b64encode(cipher).decode()},
    }

class State(ThreadingHTTPServer):
    platform='1ABC'
    created=False
    certificates=0
    seen_nonce=set()

class Scenario(BaseHTTPRequestHandler):
    def log_message(self,*args): pass
    def authenticate(self,body):
        auth=self.headers['Authorization']
        assert auth.startswith('WECHATPAY2-SHA256-RSA2048 '),auth
        kv=dict(re.findall(r'([a-z_]+)="([^"]+)"',auth))
        assert kv['mchid']=='90001' and kv['serial_no']=='A100'
        assert abs(time.time()-int(kv['timestamp']))<10
        assert kv['nonce_str'] not in self.server.seen_nonce
        self.server.seen_nonce.add(kv['nonce_str'])
        message=b'%s\n%s\n%s\n%s\n%s\n'%(self.command.encode(),self.path.encode(),kv['timestamp'].encode(),kv['nonce_str'].encode(),body)
        merchant.public_key().verify(base64.b64decode(kv['signature']),message,padding.PKCS1v15(),hashes.SHA256())
    def respond(self,state,data,signing=None,stale=False,replace=None,double=False):
        encoded=json_bytes(data)
        self.send_response(state)
        if signing:
            timestamp=str(int(time.time())-301*stale)
            nonce='SMOCK-'+str(len(self.server.seen_nonce))
            to_sign=timestamp.encode()+b'\n'+nonce.encode()+b'\n'+encoded+b'\n'
            signature=platform[signing][0].sign(to_sign,padding.PKCS1v15(),hashes.SHA256())
            self.send_header('Wechatpay-Timestamp',timestamp)
            self.send_header('Wechatpay-Nonce',nonce)
            self.send_header('Wechatpay-Serial',signing)
            self.send_header('Wechatpay-Signature',base64.b64encode(signature).decode())
            if double:
                self.send_header('Wechatpay-Nonce',nonce)
        payload=json_bytes(replace) if replace is not None else encoded
        self.send_header('Content-Type','application/json')
        self.send_header('Content-Length',str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)
    def receipt(self,number,state='SUCCESS',currency='CNY'):
        result={'out_refund_no':number, 'out_trade_no':'P10001','transaction_id':'420000000001',
            'refund_id':'wx-'+number.lower(), 'status':state, 'amount':{'total':300,'refund':118,'currency':currency}}
        if state=='SUCCESS':
            result['success_time']=now.isoformat()
        return result
    def do_GET(self):
        self.authenticate(b'')
        url=urlsplit(self.path)
        if url.path.startswith('/v3/local-test/notify/'):
            scenario = url.path.rsplit('/', 1)[1]
            transaction = {
                'mchid': '90002' if scenario == 'wrong-merchant' else '90001',
                'appid': 'wxwrong' if scenario == 'wrong-app' else 'wxmock',
                'out_trade_no': 'P10001',
                'transaction_id': '420000000001',
                'trade_state': 'CLOSED' if scenario == 'wrong-state' else 'SUCCESS',
                'trade_type': 'JSAPI',
                'payer': {'openid': 'test-payer'},
                'amount': {'total': 300, 'currency': 'USD' if scenario == 'wrong-currency' else 'CNY'},
                'success_time': now.isoformat(),
            }
            nonce = f'N{len(self.server.seen_nonce):011d}'.encode()
            encrypted = AESGCM(key_bytes).encrypt(nonce, json_bytes(transaction), b'transaction')
            if scenario == 'wrong-tag':
                encrypted = encrypted[:-1] + bytes([encrypted[-1] ^ 1])
            envelope = {
                'event_type': 'TRANSACTION.SUCCESS',
                'resource': {'algorithm': 'AEAD_AES_256_GCM', 'associated_data': 'transaction',
                             'nonce': nonce.decode(), 'ciphertext': base64.b64encode(encrypted).decode()},
            }
            self.respond(200, envelope, '1ABC' if scenario != 'unsigned' else None)
            return
        if url.path=='/v3/certificates':
            assert 'Wechatpay-Serial' not in self.headers
            self.server.certificates+=1
            active=self.server.platform
            self.respond(200,{'data':[certificate_response(active)]},active)
            return
        base,number=url.path.rsplit('/',1)
        assert base=='/v3/refund/domestic/refunds'
        assert self.headers['Wechatpay-Serial']=='1ABC'
        if number=='MISSING':
            self.respond(404,{'code':'RESOURCE_NOT_EXISTS','message':'mock'})
        elif number=='READY':
            self.respond(200,self.receipt(number),'1ABC')
        elif number=='TAMPER':
            forged=self.receipt(number)
            forged['amount']['refund']=119
            self.respond(200,self.receipt(number),'1ABC',replace=forged)
        elif number=='UNSIGNED':
            self.respond(200,self.receipt(number))
        elif number=='STALE':
            self.respond(200,self.receipt(number),'1ABC',stale=True)
        elif number=='DOUBLE':
            self.respond(200,self.receipt(number),'1ABC',double=True)
        elif number=='UNCLEAR':
            self.respond(503,{'code':'SYSTEM_ERROR'})
        elif number=='CURRENCY':
            self.respond(200,self.receipt(number,currency='USD'),'1ABC')
        elif number=='ROTATE':
            assert self.server.certificates==1
            self.server.platform='2DEF'
            self.respond(200,self.receipt(number,'ABNORMAL'),'2DEF')
        else:
            raise ValueError(number)
    def do_POST(self):
        assert self.headers['Content-Type']=='application/json'
        assert self.headers['Wechatpay-Serial']=='1ABC'
        raw=self.rfile.read(int(self.headers['Content-Length']))
        self.authenticate(raw)
        data=json.loads(raw)
        if self.path == '/v3/pay/transactions/jsapi':
            assert data['appid'] == 'wxmock' and data['mchid'] == '90001'
            assert data['out_trade_no'] == 'P10001' and data['payer']['openid'] == 'test-payer'
            assert data['amount'] == {'total': 300, 'currency': 'CNY'}
            assert data['notify_url'] == 'https://merchant.example/api/v1/public/payments/wechat/callback'
            assert datetime.fromisoformat(data['time_expire']) > datetime.now(timezone.utc)
            self.respond(200, {'prepay_id': 'prepay-mock-300'}, '1ABC')
            return
        assert self.path=='/v3/refund/domestic/refunds'
        assert not self.server.created
        self.server.created=True
        assert data=={'out_refund_no':'MISSING','transaction_id':'420000000001',
            'amount':{'total':300,'refund':118,'currency':'CNY'}}
        self.respond(200,self.receipt('MISSING','PROCESSING'),'1ABC')

httpd=State(('127.0.0.1',0),Scenario)
ctx=ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
ctx.load_cert_chain(path/'server.pem',path/'server-key.pem')
httpd.socket=ctx.wrap_socket(httpd.socket,server_side=True)
(path/'port').write_text(str(httpd.server_port)+'\n')
httpd.serve_forever()
