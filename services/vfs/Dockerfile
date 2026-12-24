ARG VFS_PYTHON_IMAGE
FROM ${VFS_PYTHON_IMAGE}
WORKDIR /vfs
COPY app ./app
USER 1000:1000
CMD ["python","-B","-m","app.main"]
