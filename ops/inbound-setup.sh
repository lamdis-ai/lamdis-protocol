#!/bin/sh
# Email in for app.lamdis.ai: <token>@in.lamdis.ai -> SES -> S3 -> the host.
#
#   ops/inbound-setup.sh
#
# Additive and safe to re-run. It does not touch lamdis.ai's own mail (MX on
# the apex stays with Google); it only adds the in.lamdis.ai subdomain.
#   1. S3 bucket lamdis-inbound-mail: private, SES may write, mail expires in 7 days
#   2. An MX record for in.lamdis.ai pointing at SES receiving in us-east-1
#   3. A receipt rule in the active rule set: in.lamdis.ai -> s3://…/incoming/,
#      with spam and virus scanning (the host refuses anything not PASS)
#   4. The shared-box role may list, read and delete in that bucket
# The box gets the env from /opt/box/fetch-env.sh (the lamdis-app entry). Redeploy after:
#   LAMDIS_INBOUND_DOMAIN=in.lamdis.ai
#   LAMDIS_INBOUND_BUCKET=lamdis-inbound-mail
set -eu
P="${AWS_PROFILE:-aws-admin}"
R=us-east-1
ACCT=730082756200
BUCKET=lamdis-inbound-mail
DOMAIN=in.lamdis.ai
ZONE=Z04205732ASL07A280MKY
ROLE=shared-box
aws() { command aws --profile "$P" --region "$R" "$@"; }

aws s3api head-bucket --bucket "$BUCKET" 2>/dev/null || aws s3api create-bucket --bucket "$BUCKET" >/dev/null
aws s3api put-public-access-block --bucket "$BUCKET" --public-access-block-configuration \
  BlockPublicAcls=true,IgnorePublicAcls=true,BlockPublicPolicy=true,RestrictPublicBuckets=true
aws s3api put-bucket-encryption --bucket "$BUCKET" --server-side-encryption-configuration \
  '{"Rules":[{"ApplyServerSideEncryptionByDefault":{"SSEAlgorithm":"AES256"}}]}'
aws s3api put-bucket-lifecycle-configuration --bucket "$BUCKET" --lifecycle-configuration \
  '{"Rules":[{"ID":"expire","Status":"Enabled","Filter":{"Prefix":""},"Expiration":{"Days":7}}]}'
aws s3api put-bucket-policy --bucket "$BUCKET" --policy "{\"Version\":\"2012-10-17\",\"Statement\":[{\"Sid\":\"SESPut\",\"Effect\":\"Allow\",\"Principal\":{\"Service\":\"ses.amazonaws.com\"},\"Action\":\"s3:PutObject\",\"Resource\":\"arn:aws:s3:::$BUCKET/incoming/*\",\"Condition\":{\"StringEquals\":{\"AWS:SourceAccount\":\"$ACCT\"}}}]}"

aws route53 change-resource-record-sets --hosted-zone-id "$ZONE" --change-batch \
  "{\"Changes\":[{\"Action\":\"UPSERT\",\"ResourceRecordSet\":{\"Name\":\"$DOMAIN\",\"Type\":\"MX\",\"TTL\":300,\"ResourceRecords\":[{\"Value\":\"10 inbound-smtp.$R.amazonaws.com\"}]}}]}" >/dev/null

SET="$(aws ses describe-active-receipt-rule-set --query Metadata.Name --output text)"
RULE="{\"Name\":\"lamdis-inbound\",\"Enabled\":true,\"TlsPolicy\":\"Optional\",\"ScanEnabled\":true,\"Recipients\":[\"$DOMAIN\"],\"Actions\":[{\"S3Action\":{\"BucketName\":\"$BUCKET\",\"ObjectKeyPrefix\":\"incoming/\"}}]}"
if aws ses describe-receipt-rule --rule-set-name "$SET" --rule-name lamdis-inbound >/dev/null 2>&1; then
  aws ses update-receipt-rule --rule-set-name "$SET" --rule "$RULE"
else
  aws ses create-receipt-rule --rule-set-name "$SET" --rule "$RULE"
fi

aws iam put-role-policy --role-name "$ROLE" --policy-name lamdis-inbound-mail --policy-document \
  "{\"Version\":\"2012-10-17\",\"Statement\":[{\"Effect\":\"Allow\",\"Action\":\"s3:ListBucket\",\"Resource\":\"arn:aws:s3:::$BUCKET\"},{\"Effect\":\"Allow\",\"Action\":[\"s3:GetObject\",\"s3:DeleteObject\"],\"Resource\":\"arn:aws:s3:::$BUCKET/incoming/*\"}]}"

echo "Email in is set up for @$DOMAIN (rule set $SET). Add to the box env:"
echo "  LAMDIS_INBOUND_DOMAIN=$DOMAIN"
echo "  LAMDIS_INBOUND_BUCKET=$BUCKET"

# 5. The desk sends claims from its channel addresses (<token>@in.lamdis.ai).
aws iam put-role-policy --role-name "$ROLE" --policy-name lamdis-app-task-ses-send-lamdis-ai --policy-document \
  '{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["ses:SendEmail","ses:SendRawEmail"],"Resource":"arn:aws:ses:us-east-1:730082756200:identity/lamdis.ai","Condition":{"StringLike":{"ses:FromAddress":["*@lamdis.ai","*@in.lamdis.ai"]}}}]}'
