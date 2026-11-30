#!/bin/bash
# OTNET Full Auto-Deploy Script for Contabo VPS
# VPS IP: 169.58.14.99
# Run as root: bash deploy.sh

set -e

VPS_IP="169.58.14.99"
REPO="https://github.com/OTIS203/otnec.git"
APP_DIR="/opt/otnet"

echo "======================================"
echo "  OTNET Auto-Deploy — Contabo VPS"
echo "  IP: $VPS_IP"
echo "======================================"

# 1. Update system
echo "[1/8] Updating system..."
apt-get update -y && apt-get upgrade -y -q

# 2. Install Docker
echo "[2/8] Installing Docker..."
if ! command -v docker &>/dev/null; then
  curl -fsSL https://get.docker.com | sh
  systemctl enable docker
  systemctl start docker
fi

# 3. Install Docker Compose plugin
echo "[3/8] Installing Docker Compose..."
if ! docker compose version &>/dev/null 2>&1; then
  apt-get install -y docker-compose-plugin
fi

# 4. Install Nginx
echo "[4/8] Installing Nginx..."
apt-get install -y nginx

# 5. Clone / update repo
echo "[5/8] Getting OTNET code..."
if [ -d "$APP_DIR/.git" ]; then
  cd "$APP_DIR" && git pull origin main
else
  git clone "$REPO" "$APP_DIR"
fi
cd "$APP_DIR"

# 6. Create .env
echo "[6/8] Creating production .env..."
cat > "$APP_DIR/.env" <<EOF
NETSCOPE_SECRET_KEY=$(openssl rand -hex 32)
POSTGRES_USER=otnet
POSTGRES_PASSWORD=$(openssl rand -hex 16)
POSTGRES_DB=otnet_db
NEXT_PUBLIC_API_URL=http://${VPS_IP}:8000
NEXT_PUBLIC_WS_URL=ws://${VPS_IP}:8000/api/v1/ws/live
SUPABASE_DB_URL=postgresql://postgres.wynjuogeknkkjohybmkn:alayebaba%40203@aws-0-eu-central-1.pooler.supabase.com:6543/postgres?sslmode=require
EOF

# 7. Set up Nginx config
echo "[7/8] Configuring Nginx..."
cp "$APP_DIR/deploy/nginx/otnet.conf" /etc/nginx/conf.d/otnet.conf
nginx -t && systemctl restart nginx && systemctl enable nginx

# 8. Launch with Docker Compose
echo "[8/8] Starting OTNET containers..."
cd "$APP_DIR"
docker compose -f deploy/docker-compose.prod.yml up -d --build

echo ""
echo "======================================"
echo "✅ OTNET is LIVE!"
echo ""
echo "   Backend API:  http://${VPS_IP}:8000"
echo "   Health check: http://${VPS_IP}:8000/health"
echo ""
echo "   Now deploy frontend to Vercel:"
echo "   → Set NEXT_PUBLIC_API_URL = http://${VPS_IP}:8000"
echo "======================================"
