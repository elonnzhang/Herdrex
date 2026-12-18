FROM debian:bookworm-slim
RUN apt-get -o Acquire::Retries=8 update && apt-get -o Acquire::Retries=8 install -y --no-install-recommends openssh-server tmux procps perl && rm -rf /var/lib/apt/lists/* \
 && mkdir -p /run/sshd && useradd -m -s /bin/bash hx \
 && sed -i 's/^#\?PasswordAuthentication.*/PasswordAuthentication no/' /etc/ssh/sshd_config \
 && echo 'AllowStreamLocalForwarding yes' >> /etc/ssh/sshd_config
COPY --chown=hx:hx authorized_keys /home/hx/.ssh/authorized_keys
COPY --chown=hx:hx --chmod=755 herdr herdr-core /home/hx/.local/bin/
RUN chmod 700 /home/hx/.ssh && chmod 600 /home/hx/.ssh/authorized_keys && ln -s herdr-core /home/hx/.local/bin/hc && chown -h hx:hx /home/hx/.local/bin/hc
EXPOSE 22
CMD ["/usr/sbin/sshd", "-D", "-e"]
